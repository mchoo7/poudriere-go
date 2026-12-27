package storage

import (
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Unresolved marks a provisional plan with no jobs. It can be filled once
// dependency discovery succeeds, including after a crash during discovery.
const Unresolved = "unresolved"

type Plan struct {
	ABI, StagedToken string
	PlanningRun      int64
	Inputs
	Resolved                                                     []Job
	LegacyHash                                                   string
	Name, Token, Jail, Tree, Set, Overlays, Hash, GitHash, Dirty string
	Started                                                      int64
	Workers                                                      int
	Dry, Tracking, Fresh, Existing                               bool
	Jobs                                                         []Job
}

type Job struct {
	Options, Distfiles                                            []string
	Action                                                        string
	Producer, Origin, Flavor, Subpackage, Package, Inputs, Reason string
	Priority                                                      int
	BuildDeps, Runtime, Outputs                                   []string
	ToBuild                                                       bool
}

type Result struct {
	Packages               map[string]Package
	FailureReason          string
	Sizes                  map[string]int64
	Producer, Kind, Detail string
	Elapsed                int
	Ready, Available       bool
	Digests                map[string]string
}

// LostCompletion means the archive was collected before the worker died.
// Preserve the original phase spelling when reading older journals.
func (o Result) LostCompletion() bool {
	return o.Kind == "failed" && strings.HasPrefix(o.Detail, "build_port_done ")
}

type Run struct {
	Token                string
	db                   *DB
	BuildID, ID, Started int64
	ids                  map[string]int64
}

func event(tx *sql.Tx, build int64, job any, kind string) error {
	res, err := tx.Exec("INSERT INTO build_events(build_id,job_id,kind,at) VALUES(?,?,?,unixepoch())", build, job, kind)
	if err == nil {
		if id, _ := res.LastInsertId(); id%256 == 0 {
			_, err = tx.Exec("DELETE FROM build_events WHERE id<=?", id-8192)
		}
	}
	return err
}

func insert(tx *sql.Tx, q string, args ...any) (int64, error) {
	res, err := tx.Exec(q, args...)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// Start validates the immutable plan, closes abandoned attempts and imports
// older journals in one transaction. The caller holds the master lock.
func (d *DB) Start(p Plan, imported []Result) (*Run, []Result, error) {
	r := &Run{db: d, Token: p.Token, ids: make(map[string]int64, len(p.Jobs))}
	var saved []Result
	err := d.Update(func(tx *sql.Tx) error {
		var token, hash, state, environment, policy string
		var wasDry bool
		stage := "planning"
		err := tx.QueryRow("SELECT id,token,plan_hash,started_at,state,environment,policy_hash,dry FROM builds WHERE name=?", p.Name).Scan(&r.BuildID, &token, &hash, &r.Started, &state, &environment, &policy, &wasDry)
		if err == nil && (p.Fresh || state == "planning_failed" && !p.Existing) {
			if _, err = tx.Exec("DELETE FROM builds WHERE id=?", r.BuildID); err != nil {
				return err
			}
			err = sql.ErrNoRows
		}
		switch {
		case errors.Is(err, sql.ErrNoRows):
			if p.Existing || p.Token == "" {
				return errors.New("missing build identity")
			}
			r.Started = p.Started
			r.BuildID, err = insert(tx, `INSERT INTO builds(name,token,jail,tree,set_name,overlays,git_hash,git_dirty,plan_hash,started_at,state,status,dry,tracking)
 VALUES(?,?,?,?,?,?,?,?,?,?,'running','parallel_build:',?,?)`, p.Name, p.Token, p.Jail, p.Tree, p.Set, p.Overlays, p.GitHash, p.Dirty, p.Hash, p.Started, p.Dry, p.Tracking)
			if err != nil {
				return err
			}
			if err = r.plan(tx, p.Jobs); err != nil {
				return err
			}
			if err = r.resolution(tx, p); err != nil {
				return err
			}
			for _, o := range imported {
				if err = r.complete(tx, o); err != nil {
					return err
				}
			}
		case err != nil:
			return err
		case token == p.Token && p.Existing && (hash == Unresolved || state == "planning_failed"):
			if p.PlanningRun != 0 {
				if err = tx.QueryRow("SELECT id FROM build_runs WHERE id=? AND build_id=? AND state='planning' AND ended_at IS NULL", p.PlanningRun, r.BuildID).Scan(&r.ID); err != nil {
					return err
				}
				if _, err = tx.Exec("UPDATE build_runs SET workers=? WHERE id=?", p.Workers, r.ID); err != nil {
					return err
				}
			} else if err = interrupt(tx, r.BuildID, 0); err != nil {
				return err
			}
			for _, table := range []string{"build_stats", "requested_origins", "plan_ports"} {
				if _, err = tx.Exec("DELETE FROM "+table+" WHERE build_id=?", r.BuildID); err != nil {
					return err
				}
			}
			if _, err = tx.Exec("UPDATE builds SET metadata_saved=0,plan_hash=?,overlays=?,git_hash=?,git_dirty=?,dry=?,tracking=?,status='parallel_build:',ended_at=NULL WHERE id=?", p.Hash, p.Overlays, p.GitHash, p.Dirty, p.Dry, p.Tracking, r.BuildID); err != nil {
				return err
			}
			if err = r.plan(tx, p.Jobs); err != nil {
				return err
			}
			if err = r.resolution(tx, p); err != nil {
				return err
			}
		default:
			stage = "recovering"
			if wasDry {
				if err = resetPreview(tx, r.BuildID); err != nil {
					return err
				}
			}
			if token != p.Token || (hash != p.Hash && !(environment == "" && p.LegacyHash != "" && hash == p.LegacyHash)) || (environment != "" && environment != p.Environment) {
				return errors.New("saved build plan differs, use another -B name")
			}
			if policy != "" && policy != p.Policy {
				return errors.New("saved build policy differs, use another -B name")
			}
			if err = r.upgradeInventory(tx, p.Jobs); err != nil {
				return err
			}
			// Older plans only retained the execution queue. Dry runs have
			// no staged generation to bind the reused packages to.
			if (environment == "" && p.Environment != "") || (wasDry && !p.Dry) {
				if _, err = tx.Exec("DELETE FROM plan_ports WHERE build_id=?", r.BuildID); err != nil {
					return err
				}
				if _, err = tx.Exec("DELETE FROM requested_origins WHERE build_id=?", r.BuildID); err != nil {
					return err
				}
				if err = r.resolution(tx, p); err != nil {
					return err
				}
				if _, err = tx.Exec("UPDATE builds SET plan_hash=?,metadata_saved=0 WHERE id=?", p.Hash, r.BuildID); err != nil {
					return err
				}
			}
			if err = interrupt(tx, r.BuildID, 0); err != nil {
				return err
			}
			if _, err = tx.Exec(`UPDATE builds SET state='running',status='parallel_build:',ended_at=NULL,policy_hash=?,dry=?,tracking=?,deleting=0 WHERE id=?`, p.Policy, p.Dry, p.Tracking, r.BuildID); err != nil {
				return err
			}
		}
		if err = r.metadata(tx, p); err != nil {
			return err
		}
		// Newly inserted plans already have all their job IDs.
		if len(r.ids) == 0 || len(imported) > 0 {
			rows, err := tx.Query("SELECT id,producer,result,detail,elapsed,package_ready FROM jobs WHERE build_id=? ORDER BY ordinal", r.BuildID)
			if err != nil {
				return err
			}
			defer rows.Close()
			for rows.Next() {
				var id int64
				var o Result
				if err = rows.Scan(&id, &o.Producer, &o.Kind, &o.Detail, &o.Elapsed, &o.Ready); err != nil {
					return err
				}
				r.ids[o.Producer] = id
				if o.Kind != "queued" {
					saved = append(saved, o)
				}
			}
			if err = rows.Err(); err != nil {
				return err
			}
			if len(r.ids) != len(p.Jobs) {
				return errors.New("incomplete saved build plan")
			}
			for _, job := range p.Jobs {
				if r.ids[job.Producer] == 0 {
					return fmt.Errorf("missing saved job %s", job.Producer)
				}
			}
		}
		if err = r.ready(tx, 0); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE builds SET state=?,export_pending=0 WHERE id=?", stage, r.BuildID); err != nil {
			return err
		}
		if r.ID == 0 {
			r.ID, err = insert(tx, "INSERT INTO build_runs(build_id,started_at,state,workers,run_number) VALUES(?,unixepoch(),?,?,(SELECT coalesce(max(run_number),0)+1 FROM build_runs WHERE build_id=?))", r.BuildID, stage, p.Workers, r.BuildID)
			if err != nil {
				return err
			}
		}
		return event(tx, r.BuildID, nil, stage)
	})
	return r, saved, err
}

// Archives reads all expected outputs before opening a run. The caller
// holds the master lock, so hashing package files needs no write transaction.
func (d *DB) Archives(p Plan) (map[string]map[string]string, error) {
	rows, err := d.Query(`SELECT j.producer,o.pkgname,o.digest FROM builds b JOIN jobs j ON b.id=j.build_id
 JOIN job_outputs o ON j.id=o.job_id WHERE b.name=? AND b.token=? AND (b.plan_hash=? OR (b.environment='' AND b.plan_hash=?)) AND o.digest IS NOT NULL`, p.Name, p.Token, p.Hash, p.LegacyHash)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := make(map[string]map[string]string)
	for rows.Next() {
		var job, name, digest string
		if err = rows.Scan(&job, &name, &digest); err != nil {
			return nil, err
		}
		if out[job] == nil {
			out[job] = make(map[string]string)
		}
		out[job][name] = digest
	}
	return out, rows.Err()
}

func (r *Run) plan(tx *sql.Tx, jobs []Job) error {
	job, err := tx.Prepare(`INSERT INTO jobs(build_id,producer,origin,flavor,subpackage,pkgname,priority,inputs,reason,ordinal,search,plan_order,queue_order,to_build) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	defer job.Close()
	edge, err := tx.Prepare("INSERT OR IGNORE INTO job_dependencies VALUES(?,?,?)")
	if err != nil {
		return err
	}
	defer edge.Close()
	output, err := tx.Prepare("INSERT INTO job_outputs(job_id,pkgname) VALUES(?,?)")
	if err != nil {
		return err
	}
	defer output.Close()
	owners := make(map[string]int64, len(jobs))
	n := 0
	// Queued inventories use lexical display order. Completed jobs use
	// commit order within the legacy result categories.
	display := make([]string, len(jobs))
	order := make([]int, len(jobs))
	for i, t := range jobs {
		display[i] = t.Origin
		if t.Flavor != "" {
			display[i] += "@" + t.Flavor
		}
		display[i] += " " + t.Package
		order[i] = i
	}
	slices.SortFunc(order, func(a, b int) int { return strings.Compare(display[a], display[b]) })
	for i, idx := range order {
		t := jobs[idx]
		search := strings.ToLower(strings.Join([]string{t.Package, t.Origin, t.Flavor, t.Reason}, "\x1f"))
		res, e := job.Exec(r.BuildID, t.Producer, t.Origin, t.Flavor, t.Subpackage, t.Package, t.Priority, t.Inputs, t.Reason, i, search, idx, i, t.ToBuild)
		if e != nil {
			return e
		}
		id, e := res.LastInsertId()
		if e != nil {
			return e
		}
		r.ids[t.Producer] = id
		if t.ToBuild {
			n++
		}
		owners[t.Producer] = id
		for _, pkg := range t.Outputs {
			owners[pkg] = id
			if _, e = output.Exec(id, pkg); e != nil {
				return e
			}
		}
	}
	for _, t := range jobs {
		for _, dep := range t.BuildDeps {
			if _, err = edge.Exec(r.ids[t.Producer], r.ids[dep], "build"); err != nil {
				return err
			}
		}
		for _, dep := range t.Runtime {
			if id, ok := owners[dep]; ok && id != r.ids[t.Producer] {
				if _, err = edge.Exec(r.ids[t.Producer], id, "run"); err != nil {
					return err
				}
			}
		}
	}
	for _, key := range []string{"queued", "tobuild", "built", "failed", "skipped", "ignored", "inspected", "fetched"} {
		v := 0
		if key == "queued" {
			v = len(jobs)
		} else if key == "tobuild" {
			v = n
		}
		if _, err = tx.Exec("INSERT INTO build_stats VALUES(?,?,?)", r.BuildID, key, v); err != nil {
			return err
		}
	}
	return nil
}

func (r *Run) BeginJob(key string, worker int, path string, offset, clock int64) error {
	now := time.Now().Unix()
	return r.db.Update(func(tx *sql.Tx) error {
		id := r.ids[key]
		// The last writer may have been killed before recording its offset.
		if _, err := tx.Exec("UPDATE logs SET end_offset=? WHERE end_offset IS NULL AND attempt_id IN (SELECT id FROM job_attempts WHERE job_id=?)", offset, id); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE job_phases SET end_offset=? WHERE end_offset IS NULL AND attempt_id IN (SELECT id FROM job_attempts WHERE job_id=?)", offset, id); err != nil {
			return err
		}
		a, err := insert(tx, `INSERT INTO job_attempts(job_id,run_id,builder,state,started_at,start_clock) VALUES(?,?,?,'running',?,?)`, id, r.ID, worker, now, clock)
		if err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO publication_intents(attempt_id,pkgname,state) SELECT ?,pkgname,'writing' FROM job_outputs WHERE job_id=?", a, id); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO logs(attempt_id,path,start_offset) VALUES(?,?,?)", a, path, offset); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE jobs SET state='running' WHERE id=?", id); err != nil {
			return err
		}
		if _, err = tx.Exec("INSERT INTO job_phases(attempt_id,phase,started_at,start_offset,start_clock) VALUES(?,'starting',?,?,?)", a, now, offset, clock); err != nil {
			return err
		}
		return event(tx, r.BuildID, id, "starting")
	})
}

func (r *Run) Phase(key, phase string, offset, clock int64) error {
	now := time.Now().Unix()
	return r.db.Update(func(tx *sql.Tx) error {
		id := r.ids[key]
		var a int64
		if err := tx.QueryRow("SELECT id FROM job_attempts WHERE job_id=? AND run_id=? AND ended_at IS NULL", id, r.ID).Scan(&a); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE job_phases SET ended_at=?,end_offset=? WHERE attempt_id=? AND ended_at IS NULL", now, offset, a); err != nil {
			return err
		}
		if _, err := tx.Exec("INSERT INTO job_phases(attempt_id,phase,started_at,start_offset,start_clock) VALUES(?,?,?,?,?)", a, phase, now, offset, clock); err != nil {
			return err
		}
		return event(tx, r.BuildID, id, phase)
	})
}

func (r *Run) Commit(o Result, offset int64) error {
	return r.db.Update(func(tx *sql.Tx) error {
		var a int64
		err := tx.QueryRow("SELECT id FROM job_attempts WHERE job_id=? AND run_id=? AND ended_at IS NULL", r.ids[o.Producer], r.ID).Scan(&a)
		if err == nil {
			if _, err = tx.Exec("UPDATE job_attempts SET state=?,detail=?,failure_reason=?,ended_at=unixepoch() WHERE id=?", o.Kind, o.Detail, o.FailureReason, a); err != nil {
				return err
			}
			if _, err = tx.Exec("UPDATE logs SET end_offset=? WHERE attempt_id=?", offset, a); err != nil {
				return err
			}
			if _, err = tx.Exec("UPDATE job_phases SET end_offset=?,ended_at=unixepoch() WHERE attempt_id=? AND ended_at IS NULL", offset, a); err != nil {
				return err
			}
		} else if !errors.Is(err, sql.ErrNoRows) || o.Kind != "ignored" && o.Kind != "skipped" {
			return err
		}
		if err = r.complete(tx, o); err != nil {
			return err
		}
		if _, err = tx.Exec("UPDATE publication_intents SET state='absent' WHERE attempt_id=? AND state='writing'", a); err != nil {
			return err
		}
		return r.ready(tx, r.ids[o.Producer])
	})
}

func (r *Run) complete(tx *sql.Tx, o Result) error {
	switch o.Kind {
	case "built", "failed", "ignored", "skipped", "fetched", "inspected":
	default:
		return fmt.Errorf("invalid result %q", o.Kind)
	}
	id := r.ids[o.Producer]
	var blocked any
	if o.Kind == "skipped" {
		blocked = r.ids[o.Detail]
		if _, err := tx.Exec("UPDATE jobs SET impact=impact+1 WHERE id=?", blocked); err != nil {
			return err
		}
	}
	res, err := tx.Exec(`UPDATE jobs SET state=?,result=?,detail=?,elapsed=?,blocked_by=?,available=?,package_ready=?,
 ordinal=(SELECT coalesce(max(id),0)+1 FROM build_events),
 search=foldcase(pkgname||char(31)||origin||char(31)||flavor||char(31)||
 CASE WHEN ? IS NOT NULL THEN 'Blocked by '||(SELECT pkgname FROM jobs WHERE id=?) ELSE ? END)
 WHERE id=? AND result='queued'`, o.Kind, o.Kind, o.Detail, o.Elapsed, blocked, o.Available, o.Ready, blocked, blocked, strings.TrimSpace(o.Detail), id)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("invalid completion for %s", o.Producer)
	}
	if o.Kind == "failed" {
		phase, reason, _ := strings.Cut(o.Detail, " ")
		if _, err = tx.Exec("UPDATE jobs SET failure_phase=?,failure_class=?,failure_reason=? WHERE id=?", phase, strings.TrimSpace(reason), o.FailureReason, id); err != nil {
			return err
		}
	}
	var writer *PackageWriter
	if len(o.Packages) != 0 {
		if len(o.Packages) != len(o.Digests) {
			return errors.New("package metadata does not match verified outputs")
		}
		if writer, err = PreparePackages(tx); err != nil {
			return err
		}
	}
	for name, digest := range o.Digests {
		if err = r.output(tx, writer, id, o, name, digest); err != nil {
			return err
		}
	}
	res, err = tx.Exec("UPDATE build_stats SET n=n+1 WHERE build_id=? AND kind=?", r.BuildID, o.Kind)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("invalid result %s", o.Kind)
	}
	if o.LostCompletion() {
		if _, err = tx.Exec("UPDATE build_stats SET n=n+1 WHERE build_id=? AND kind='built'", r.BuildID); err != nil {
			return err
		}
	}
	return event(tx, r.BuildID, id, o.Kind)
}

// On an unclean stop the last event or resource sample is the last
// known point of execution. Do not count the outage as time spent building.
func lastActivity(tx *sql.Tx, build int64) (int64, error) {
	var at int64
	err := tx.QueryRow(`SELECT max(started_at,coalesce((SELECT at FROM build_events WHERE build_id=?1 ORDER BY id DESC LIMIT 1),0),
 coalesce((SELECT started_at FROM build_runs WHERE build_id=?1 ORDER BY id DESC LIMIT 1),0)) FROM builds WHERE id=?1`, build).Scan(&at)
	return at, err
}

func interrupt(tx *sql.Tx, build, at int64) error {
	if at == 0 {
		var err error
		if at, err = lastActivity(tx, build); err != nil {
			return err
		}
	}
	for _, q := range []string{
		"UPDATE job_phases SET ended_at=max(started_at,?2) WHERE ended_at IS NULL AND attempt_id IN (SELECT a.id FROM job_attempts a JOIN build_runs r ON r.id=a.run_id WHERE r.build_id=?1 AND a.ended_at IS NULL)",
		"UPDATE job_attempts SET state='interrupted',ended_at=max(started_at,?2) WHERE ended_at IS NULL AND run_id IN (SELECT id FROM build_runs WHERE build_id=?1)",
		"UPDATE build_runs SET state='crashed',reason='coordinator stopped unexpectedly',ended_at=max(started_at,?2) WHERE build_id=?1 AND ended_at IS NULL",
	} {
		if _, err := tx.Exec(q, build, at); err != nil {
			return err
		}
	}
	for _, q := range []string{
		"UPDATE publication_intents SET state='interrupted' WHERE state='writing' AND attempt_id IN (SELECT a.id FROM job_attempts a JOIN build_runs r ON r.id=a.run_id WHERE r.build_id=?)",
		"UPDATE jobs SET state='pending' WHERE state='running' AND build_id=?",
	} {
		if _, err := tx.Exec(q, build); err != nil {
			return err
		}
	}
	return nil
}

func (r *Run) Transition(state, status string, ended int64) error {
	return r.transition(state, status, "", ended)
}

// Finish keeps a run's diagnostic separate from the legacy status token.
func (r *Run) Finish(state, status, reason string, ended int64) error {
	if ended <= 0 {
		return errors.New("missing run end time")
	}
	return r.transition(state, status, reason, ended)
}

func (r *Run) transition(state, status, reason string, ended int64) error {
	return r.db.Update(func(tx *sql.Tx) error {
		if _, err := tx.Exec("UPDATE builds SET state=?,status=?,ended_at=NULLIF(?,0),export_pending=? WHERE id=?", state, status, ended, ended != 0, r.BuildID); err != nil {
			return err
		}
		if _, err := tx.Exec("UPDATE build_runs SET state=?,reason=?,ended_at=NULLIF(?,0) WHERE id=?", state, reason, ended, r.ID); err != nil {
			return err
		}
		if ended != 0 {
			if err := interrupt(tx, r.BuildID, ended); err != nil {
				return err
			}
			if state == "interrupted" || state == "crashed" {
				if err := r.ready(tx, 0); err != nil {
					return err
				}
			}
		}
		return event(tx, r.BuildID, nil, state)
	})
}

func (r *Run) Sample(load, swap string, elapsed, clock, memory int64) error {
	return r.db.Update(func(tx *sql.Tx) error {
		if _, err := tx.Exec("INSERT INTO resource_samples(build_id,at,elapsed,loadavg,swap,clock,memory_bytes) VALUES(?,?,?,?,?,?,nullif(?,0))", r.BuildID, time.Now().Unix(), elapsed, load, swap, clock, memory); err != nil {
			return err
		}
		if _, err := tx.Exec("DELETE FROM resource_samples WHERE build_id=? AND id <= (SELECT id FROM resource_samples WHERE build_id=? ORDER BY id DESC LIMIT 1 OFFSET 3600)", r.BuildID, r.BuildID); err != nil {
			return err
		}
		return event(tx, r.BuildID, nil, "sample")
	})
}

// Recover is called under the master lock after worker reclamation. A
// terminal commit can precede the last legacy status-file rename.
func (d *DB) Recover(name, token string, published bool) (status string, ended int64, err error) {
	err = d.Update(func(tx *sql.Tx) error {
		var id int64
		var state string
		if e := tx.QueryRow("SELECT id,state,status,coalesce(ended_at,0) FROM builds WHERE name=? AND token=?", name, token).Scan(&id, &state, &status, &ended); e != nil {
			return e
		}
		if ended != 0 {
			return nil
		}
		at, e := lastActivity(tx, id)
		if e != nil {
			return e
		}
		ended = at
		if published && state == "publishing" {
			status, state = "stopped:done:", "completed"
			if _, e := tx.Exec("UPDATE build_runs SET state=?,reason=?,ended_at=? WHERE build_id=? AND ended_at IS NULL", state, "recovered repository publication", ended, id); e != nil {
				return e
			}
		} else {
			if e := interrupt(tx, id, ended); e != nil {
				return e
			}
			r := Run{BuildID: id}
			if e := r.ready(tx, 0); e != nil {
				return e
			}
			status, state = "stopped:crashed:", "crashed"
		}
		if _, e := tx.Exec("UPDATE builds SET state=?,status=?,ended_at=?,export_pending=1 WHERE id=?", state, status, ended, id); e != nil {
			return e
		}
		return event(tx, id, nil, state)
	})
	return
}
