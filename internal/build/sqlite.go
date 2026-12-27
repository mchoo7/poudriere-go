package build

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"poudriere/internal/storage"
)

// A copied log tree, an older installation and an unprivileged process
// without database access all continue to use the file protocol.
func token(r *os.Root) string {
	t := small(r, "dbid")
	if len(t) != 32 {
		return ""
	}
	return t
}

func (s *Store) reader(master string) *storage.DB {
	if !Valid(master) {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.readers == nil {
		return nil
	}
	if db := s.readers[master]; db != nil {
		return db
	}
	db, err := storage.Open(s.root.Name(), master, false)
	if err != nil {
		return nil
	}
	s.readers[master] = db
	return db
}

type indexedSummary struct {
	Summary
	token string
}

const summaryQuery = `SELECT b.name,b.token,b.jail,b.tree,b.set_name,b.status,b.started_at,coalesce(b.ended_at,''),b.git_hash,b.git_dirty,b.overlays,s.kind,s.n,
 CASE WHEN b.tracking AND s.kind='queued' THEN
 (SELECT count(*) FROM jobs WHERE build_id=b.id AND result='queued' AND state<>'running') ELSE 0 END
 FROM builds b JOIN build_stats s ON s.build_id=b.id WHERE b.deleting=0`

type summaryReader interface {
	Query(string, ...any) (*sql.Rows, error)
}

func summaries(db summaryReader, master, where string, args ...any) map[string]indexedSummary {
	rows, err := db.Query(summaryQuery+where, args...)
	if err != nil {
		return nil
	}
	defer rows.Close()
	out := map[string]indexedSummary{}
	for rows.Next() {
		var b indexedSummary
		var key, value string
		var remaining int
		if rows.Scan(&b.Name, &b.token, &b.Jail, &b.Tree, &b.Set, &b.Status, &b.Started, &b.Ended, &b.GitHash, &b.GitDirty, &b.Overlays, &key, &value, &remaining) != nil {
			return nil
		}
		b.Master = master
		b.Stats = out[b.Name].Stats
		if b.Stats == nil {
			b.Stats = make(map[string]string, 8)
		}
		b.Stats[key] = value
		if remaining > 0 {
			b.Stats["remaining"] = strconv.Itoa(remaining)
		}
		out[b.Name] = b
	}
	if rows.Err() != nil {
		return nil
	}
	return out
}

func (s *Store) indexSummary(root *os.Root, master, name string) (Summary, bool) {
	t := token(root)
	if t != "" {
		if db := s.reader(master); db != nil {
			b, ok := summaries(db, master, " AND b.name=? AND b.token=?", name, t)[name]
			return b.Summary, ok
		}
	}
	return Summary{}, false
}

func (s *Store) indexHistory(master string) map[string]indexedSummary {
	if db := s.reader(master); db != nil {
		return summaries(db, master, "")
	}
	return nil
}

type PortDetail struct {
	Reason       string
	Failure      string
	FailurePhase int64
}

type Page struct {
	Details        map[string]PortDetail
	Name           string
	Rows, Blockers []Row
	Chains         map[string]string
	Total          int
}

const rowQuery = `SELECT j.pkgname,j.origin,j.flavor,j.result,j.detail,j.elapsed,j.reason,j.impact,coalesce(d.pkgname,'')
 FROM jobs j LEFT JOIN jobs d ON d.id=j.blocked_by `

func queryRows(tx *sql.Tx, tracking bool, where string, args ...any) ([]Row, error) {
	query := rowQuery
	if tracking {
		query = strings.Replace(query, "j.detail,j.elapsed", "CASE WHEN j.result='queued' AND j.state<>'running' THEN CASE WHEN j.state='ready' THEN 'ready-to-run' ELSE 'waiting-on-dependency' END ELSE j.detail END,j.elapsed", 1)
	}
	rows, err := tx.Query(query+where, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Row{}
	for rows.Next() {
		var row Row
		var detail, reason, blocked string
		var elapsed int
		if err = rows.Scan(&row.Package, &row.Origin, &row.Flavor, &row.Result, &detail, &elapsed, &reason, &row.Impact, &blocked); err != nil {
			return nil, err
		}
		detail = strings.TrimSpace(strings.ReplaceAll(strings.ReplaceAll(detail, "\n", " "), "\r", " "))
		switch row.Result {
		case "failed":
			row.Phase, row.Error, _ = strings.Cut(detail, " ")
			row.Elapsed = strconv.Itoa(elapsed)
		case "built":
			row.Elapsed = strconv.Itoa(elapsed)
		case "queued":
			if tracking && detail != "" {
				row.Origin, row.Flavor, row.Status = "", "", detail
			} else {
				row.Reason = reason
			}
		case "skipped":
			row.Depends = blocked
		case "ignored", "inspected":
			row.Reason = detail
		}
		out = append(out, row)
	}
	return out, rows.Err()
}

// PortPage uses a single read snapshot for counts, the visible window and
// the skip chains. Ordering expressions never contain request data.
func (s *Store) PortPage(master, name, filter, search, order string, page, size int, html bool) (Page, bool) {
	var out Page
	if size < 1 || size > 200 {
		return out, false
	}
	root, name, err := s.openBuild(master, name)
	if err != nil {
		return out, false
	}
	t := token(root)
	root.Close()
	if t == "" {
		return out, false
	}
	db := s.reader(master)
	if db == nil {
		return out, false
	}
	tx, err := db.Begin()
	if err != nil {
		return out, false
	}
	defer tx.Rollback()
	var id int64
	var tracking bool
	if tx.QueryRow("SELECT id,tracking FROM builds WHERE name=? AND token=? AND deleting=0", name, t).Scan(&id, &tracking) != nil {
		return out, false
	}
	out.Name = name
	where := " WHERE j.build_id=?"
	args := []any{id}
	if filter != "" {
		where += " AND j.result=?"
		args = append(args, strings.ToLower(filter))
	}
	if q := strings.ToLower(strings.TrimSpace(search)); q != "" {
		if tracking {
			where += " AND instr(CASE WHEN j.result='queued' AND j.state<>'running' THEN foldcase(j.pkgname)||char(31)||CASE WHEN j.state='ready' THEN 'ready-to-run' ELSE 'waiting-on-dependency' END ELSE j.search END,?)"
		} else {
			where += " AND instr(j.search,?)"
		}
		args = append(args, q)
	}
	if len(args) == 1 {
		err = tx.QueryRow("SELECT n FROM build_stats WHERE build_id=? AND kind='queued'", id).Scan(&out.Total)
	} else {
		err = tx.QueryRow("SELECT count(*) FROM jobs j"+where, args...).Scan(&out.Total)
	}
	if err != nil {
		return out, false
	}
	key := map[string]string{"package": "j.pkgname", "origin": "j.origin", "status": "j.result", "elapsed": "j.elapsed", "impact": "j.impact"}[strings.TrimPrefix(order, "-")]
	fallback := "j.rank,j.ordinal"
	if tracking {
		fallback = "j.rank,CASE WHEN j.result='queued' AND j.state='running' THEN 1 ELSE 0 END,CASE WHEN j.result='queued' AND j.state<>'running' THEN j.plan_order ELSE j.ordinal END"
		if key == "j.origin" {
			key = "CASE WHEN j.result='queued' AND j.state<>'running' THEN '' ELSE j.origin END"
		}
	}
	if key == "j.pkgname" {
		fallback = "j.id"
	}
	if key != "" {
		if strings.HasPrefix(order, "-") {
			key += " DESC"
		}
		key += ","
	}
	start := (min(max(1, page), max(1, (out.Total+size-1)/size)) - 1) * size
	out.Rows, err = queryRows(tx, tracking, where+" ORDER BY "+key+fallback+" LIMIT ? OFFSET ?", append(args, size, start)...)
	if err != nil {
		return Page{}, false
	}
	if html {
		out.Blockers, err = queryRows(tx, tracking, "WHERE j.build_id=? AND j.impact>0 ORDER BY j.impact DESC,j.ordinal LIMIT 5", id)
		if err != nil {
			return Page{}, false
		}
		if len(out.Rows) > 0 {
			out.Details, err = portDetails(tx, id, out.Rows)
			if err != nil {
				return Page{}, false
			}
		}
		out.Chains = map[string]string{}
		for _, v := range out.Rows {
			for name, dep := v.Package, v.Depends; dep != ""; {
				if _, exists := out.Chains[name]; exists {
					break
				}
				out.Chains[name] = dep
				name = dep
				err = tx.QueryRow("SELECT d.pkgname FROM jobs j JOIN jobs d ON j.blocked_by=d.id WHERE j.build_id=? AND j.pkgname=?", id, name).Scan(&dep)
				if errors.Is(err, sql.ErrNoRows) {
					break
				}
				if err != nil {
					return Page{}, false
				}
			}
		}
	}
	return out, true
}

func portDetails(tx *sql.Tx, id int64, visible []Row) (map[string]PortDetail, error) {
	args := []any{id}
	for _, row := range visible {
		args = append(args, row.Package)
	}
	rows, err := tx.Query(`SELECT j.pkgname,p.reason,j.failure_reason,CASE WHEN j.result='failed' THEN coalesce((
 SELECT coalesce(max(ph.id) FILTER (WHERE ph.phase=j.failure_phase),max(ph.id)) FROM job_attempts a JOIN job_phases ph ON ph.attempt_id=a.id
 WHERE a.job_id=j.id AND a.state='failed'),0) ELSE 0 END
 FROM jobs j JOIN plan_ports p ON p.build_id=j.build_id AND p.producer=j.producer
 WHERE j.build_id=? AND j.pkgname IN (?`+strings.Repeat(",?", len(visible)-1)+")", args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	details := make(map[string]PortDetail, len(visible))
	for rows.Next() {
		var pkg string
		var d PortDetail
		if err = rows.Scan(&pkg, &d.Reason, &d.Failure, &d.FailurePhase); err != nil {
			return nil, err
		}
		details[pkg] = d
	}
	return details, rows.Err()
}

// Changes returns the latest committed event for a resolved build. Only
// send a bounded hint about the changed packages. A snapshot is sufficient
// after a gap, alias change or reconnect.
func (s *Store) Changes(master, name string, after int64) (int64, []string, bool) {
	if name == "" {
		return 0, nil, false
	}
	root, resolved, err := s.openBuild(master, name)
	if err != nil {
		return 0, nil, false
	}
	t := token(root)
	root.Close()
	if t == "" {
		return 0, nil, false
	}
	db := s.reader(master)
	if db == nil {
		return 0, nil, false
	}
	var id, last int64
	if db.QueryRow(`SELECT b.id,(SELECT max(id) FROM build_events WHERE build_id=b.id)
 FROM builds b WHERE b.name=? AND b.token=? AND deleting=0`, resolved, t).Scan(&id, &last) != nil {
		return 0, nil, false
	}
	if after <= 0 || last <= after || last-after > 512 {
		return last, nil, true
	}
	rows, e := db.Query(`SELECT DISTINCT j.pkgname FROM build_events e JOIN jobs j ON j.id=e.job_id
 WHERE e.build_id=? AND e.id>? AND e.id<=? ORDER BY j.pkgname LIMIT 101`, id, after, last)
	if e != nil {
		return last, nil, true
	}
	defer rows.Close()
	var changes []string
	for rows.Next() {
		var pkg string
		if rows.Scan(&pkg) != nil {
			return last, nil, true
		}
		changes = append(changes, pkg)
	}
	if rows.Err() != nil || len(changes) > 100 {
		return last, nil, true
	}
	return last, changes, true
}

// A log remains an ordinary file. Offsets are exclusive at the end and
// never grant access to a different path.
type LogPhase struct {
	ID                  int64
	Attempt             int64
	Phase, State        string
	Start, End, Seconds int64
}

func (s *Store) LogPhases(master, name, file string, size int64) []LogPhase {
	root, resolved, err := s.openBuild(master, name)
	if err != nil {
		return nil
	}
	t := token(root)
	root.Close()
	if t == "" {
		return nil
	}
	db := s.reader(master)
	if db == nil {
		return nil
	}
	rows, err := db.Query(`SELECT p.id,dense_rank() OVER (ORDER BY a.id),p.phase,a.state,p.start_offset,coalesce(p.end_offset,?),
 max(0,coalesce(p.ended_at,unixepoch())-p.started_at)
 FROM builds b JOIN jobs j ON j.build_id=b.id JOIN job_attempts a ON a.job_id=j.id
 JOIN logs l ON l.attempt_id=a.id JOIN job_phases p ON p.attempt_id=a.id
 WHERE b.name=? AND b.token=? AND j.pkgname=? AND l.path=? ORDER BY p.id`, size, resolved, t, strings.TrimSuffix(file, ".log"), "logs/"+file)
	if err != nil {
		return nil
	}
	defer rows.Close()
	var phases []LogPhase
	for rows.Next() {
		var p LogPhase
		if rows.Scan(&p.ID, &p.Attempt, &p.Phase, &p.State, &p.Start, &p.End, &p.Seconds) != nil {
			return nil
		}
		if p.Start < 0 || p.End < p.Start || p.End > size {
			return nil
		}
		phases = append(phases, p)
	}
	if rows.Err() != nil {
		return nil
	}
	return phases
}

// Read counters, active workers and the latest sample from the same
// snapshot. Keep the original worker clock for status and legacy clients.
func (s *Store) indexBuild(root *os.Root, master, name string, ports bool) (*Build, bool) {
	t := token(root)
	if t == "" {
		return nil, false
	}
	db := s.reader(master)
	if db == nil {
		return nil, false
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, false
	}
	defer tx.Rollback()
	sum, ok := summaries(tx, master, " AND b.name=? AND b.token=?", name, t)[name]
	if !ok {
		return nil, false
	}
	var id, run int64
	var workers int
	var tracking bool
	if tx.QueryRow(`SELECT b.id,r.id,r.workers,b.tracking FROM builds b JOIN build_runs r ON b.id=r.build_id
 WHERE b.token=? ORDER BY r.id DESC LIMIT 1`, t).Scan(&id, &run, &workers, &tracking) != nil || workers < 1 || workers > 9999 {
		return nil, false
	}
	b := &Build{Summary: sum.Summary, Snap: map[string]string{}, Jobs: make([]Job, workers)}
	for i := range b.Jobs {
		b.Jobs[i] = Job{ID: fmt.Sprintf("%02d", i+1), Status: "idle:"}
	}
	rows, err := tx.Query(`SELECT a.builder,j.origin,j.flavor,j.pkgname,a.start_clock,p.phase,p.start_clock
 FROM job_attempts a JOIN jobs j ON a.job_id=j.id JOIN job_phases p ON a.id=p.attempt_id
 WHERE a.run_id=? AND a.ended_at IS NULL AND p.ended_at IS NULL`, run)
	if err != nil {
		return nil, false
	}
	defer rows.Close()
	for rows.Next() {
		var worker int
		var j Job
		if rows.Scan(&worker, &j.Origin, &j.Flavor, &j.Package, &j.Started, &j.Status, &j.Elapsed) != nil || worker < 1 || worker > workers {
			return nil, false
		}
		j.ID = b.Jobs[worker-1].ID
		b.Jobs[worker-1] = j
	}
	if rows.Err() != nil {
		return nil, false
	}
	var clock, elapsed, load, swap string
	var memory int64
	err = tx.QueryRow("SELECT clock,elapsed,loadavg,swap,coalesce(memory_bytes,0) FROM resource_samples WHERE build_id=? ORDER BY id DESC LIMIT 1", id).Scan(&clock, &elapsed, &load, &swap, &memory)
	if err == nil {
		if memory > 0 {
			b.Snap["memory_bytes"] = strconv.FormatInt(memory, 10)
		}
		b.Snap["now"], b.Snap["elapsed"] = clock, elapsed
		if load != "" {
			b.Snap["loadavg"] = load
		}
		if swap != "" {
			b.Snap["swapinfo"] = swap
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, false
	}
	if ports {
		if err = b.loadPorts(tx, root, id, tracking); err != nil {
			return nil, false
		}
	}
	return b, true
}

// loadPorts reconstructs the complete compatibility report from the same
// snapshot as its counters and active workers. Paged queries use PortPage.
func (b *Build) loadPorts(tx *sql.Tx, root *os.Root, id int64, tracking bool) error {
	b.Ports = make(map[string][]Port)
	b.Skipped = make(map[string]int)
	var incomplete bool
	err := storage.Queue(tx, id, func(v storage.QueueItem) {
		p := Port{Origin: v.Origin, Flavor: v.Flavor, Package: v.Package, Reason: v.Reason}
		b.Ports["queued"] = append(b.Ports["queued"], p)
		if !v.ToBuild.Valid {
			incomplete = true
		}
		if v.ToBuild.Bool {
			p.Reason = ""
			b.Ports["tobuild"] = append(b.Ports["tobuild"], p)
		}
	})
	if err != nil {
		return err
	}
	if incomplete {
		// Older schemas cannot distinguish a runtime skip from an initial
		// ignore. Only this inventory needs the old file until the next resume.
		list, err := readPorts(root, "tobuild")
		if err != nil {
			return err
		}
		if len(list) > 0 {
			b.Ports["tobuild"] = list
		}
	}
	if tracking {
		err = storage.Remaining(tx, id, func(pkg, status string) {
			b.Ports["remaining"] = append(b.Ports["remaining"], Port{Package: pkg, Status: status})
		})
		if err != nil {
			return err
		}
	}
	// A lost worker acknowledgment has both a built and a failed entry
	// in the old protocol. Keep both here and only the failure in Rows.
	rows, err := tx.Query(rowQuery+" WHERE j.build_id=? AND j.result<>'queued' ORDER BY j.ordinal", id)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var p Port
		var kind, detail, reason, blocked string
		var elapsed, impact int
		if err = rows.Scan(&p.Package, &p.Origin, &p.Flavor, &kind, &detail, &elapsed, &reason, &impact, &blocked); err != nil {
			return err
		}
		if impact > 0 {
			b.Skipped[p.Package] = impact
		}
		detail = strings.ReplaceAll(strings.ReplaceAll(detail, "\n", " "), "\r", " ")
		switch kind {
		case "failed":
			if (storage.Result{Kind: kind, Detail: detail}).LostCompletion() {
				built := p
				built.Elapsed = strconv.Itoa(elapsed)
				b.Ports["built"] = append(b.Ports["built"], built)
			}
			// Preserve the shell field layout even for an empty error class.
			fields := detail + " " + strconv.Itoa(elapsed)
			p.Phase, fields = word(fields)
			p.Error, fields = word(fields)
			p.Elapsed, _ = word(fields)
		case "built":
			p.Elapsed = strconv.Itoa(elapsed)
		case "ignored", "inspected":
			p.Reason = detail
		case "skipped":
			p.Depends = blocked
		}
		b.Ports[kind] = append(b.Ports[kind], p)
	}
	return rows.Err()
}
