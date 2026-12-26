package build

import (
	"cmp"
	"database/sql"
	"fmt"
	"math"
	"slices"
	"strconv"
	"strings"
)

type Run struct {
	Number  int    `json:"run"`
	State   string `json:"state"`
	Started string `json:"started"`
	Ended   string `json:"ended"`
	Reason  string `json:"reason"`
	Workers int    `json:"workers"`
	Seconds int    `json:"seconds"`
}

type Execution struct {
	Runs             []Run    `json:"runs"`
	ExecutionSeconds int      `json:"execution_seconds"`
	Reused           int      `json:"reused"`
	Architecture     string   `json:"architecture"`
	JailVersion      string   `json:"jail_version"`
	Requested        []string `json:"requested"`
	All              bool     `json:"all"`
}

func (s *Store) Execution(master, name string) (Execution, bool) {
	var out Execution
	root, resolved, e := s.openBuild(master, name)
	if e != nil {
		return out, false
	}
	key := token(root)
	root.Close()
	if key == "" {
		return out, false
	}
	db := s.reader(master)
	if db == nil {
		return out, false
	}
	tx, e := db.Begin()
	if e != nil {
		return out, false
	}
	defer tx.Rollback()
	var id int64
	if tx.QueryRow(`SELECT b.id,b.architecture,b.jail_version,b.all_ports,(SELECT count(*) FROM plan_ports WHERE build_id=b.id AND action='reused')
 FROM builds b WHERE b.name=? AND b.token=? AND b.deleting=0`, resolved, key).Scan(&id, &out.Architecture, &out.JailVersion, &out.All, &out.Reused) != nil {
		return out, false
	}
	rows, e := tx.Query(`SELECT run_number,state,started_at,coalesce(ended_at,''),coalesce(reason,''),workers,
 max(0,coalesce(ended_at,unixepoch())-started_at) FROM build_runs WHERE build_id=? ORDER BY run_number`, id)
	if e != nil {
		return out, false
	}
	defer rows.Close()
	for rows.Next() {
		var r Run
		if rows.Scan(&r.Number, &r.State, &r.Started, &r.Ended, &r.Reason, &r.Workers, &r.Seconds) != nil {
			return out, false
		}
		out.ExecutionSeconds += r.Seconds
		out.Runs = append(out.Runs, r)
	}
	if rows.Err() != nil {
		return out, false
	}
	origins, e := tx.Query("SELECT origin FROM requested_origins WHERE build_id=? ORDER BY ordinal", id)
	if e != nil {
		return out, false
	}
	defer origins.Close()
	for origins.Next() {
		var origin string
		if origins.Scan(&origin) != nil {
			return out, false
		}
		out.Requested = append(out.Requested, origin)
	}
	return out, origins.Err() == nil
}

type Trend struct {
	Class        string `json:"failure_class"`
	Master       string `json:"mastername"`
	Arch         string `json:"architecture"`
	Origin       string `json:"origin"`
	Flavor       string `json:"flavor"`
	Subpackage   string `json:"subpackage"`
	Runs         int    `json:"attempted"`
	Failures     int    `json:"failed"`
	Latest       string `json:"latest"`
	Previous     string `json:"previous"`
	Result       string `json:"result"`
	PriorResult  string `json:"previous_result"`
	Phase        string `json:"failure_phase"`
	Reason       string `json:"failure_reason"`
	PriorFailure string `json:"previous_failure"`
	Seconds      int    `json:"elapsed"`
	PriorSeconds int    `json:"previous_elapsed"`
	CurrentFile  string `json:"log,omitempty"`
	PreviousFile string `json:"previous_log,omitempty"`
}

func (t Trend) Rate() string {
	return fmt.Sprintf("%.1f%%", 100*float64(t.Failures)/float64(max(1, t.Runs)))
}

const trendKey = "origin||char(31)||flavor||char(31)||subpackage"

// For an architecture-only comparison, other masters need only contribute
// distinct failed port keys. Pass them as one bound parameter, even when
// there are more keys than SQLite permits in a parameter list.
func (s *Store) otherFailures(names []string, arch string) (string, error) {
	keys := make([]string, len(names))
	errs := make([]error, len(names))
	parallelMasters(names, func(i int, master string) {
		if db := s.reader(master); db != nil {
			errs[i] = db.QueryRow(`SELECT json_group_array(DISTINCT `+trendKey+`) FROM port_history
 WHERE result='failed' AND architecture<>?`, arch).Scan(&keys[i])
		}
	})
	var groups []string
	for i, json := range keys {
		if errs[i] != nil {
			return "", errs[i]
		}
		if len(json) > 2 {
			groups = append(groups, json[1:len(json)-1])
		}
	}
	return "[" + strings.Join(groups, ",") + "]", nil
}

type trendQuery struct {
	search, filter, arch, excluded string
	page, size                     int
}

// Count only compilations. Rank before filtering so a failure followed by
// a success remains part of the rate but is never a new failure.
func (s *Store) trendWindow(master string, q trendQuery) ([]Trend, int, error) {
	db := s.reader(master)
	if db == nil {
		return nil, 0, nil
	}
	where := "result IN ('built','failed')"
	var args []any
	if q.search != "" {
		where += " AND instr(foldcase(" + trendKey + "),?)"
		args = append(args, q.search)
	}
	match := "rn=1"
	if q.arch != "" {
		where += " AND architecture=?"
		args = append(args, q.arch)
		match += " AND failures>0 AND (" + trendKey + ") NOT IN (SELECT value FROM json_each(?))"
		args = append(args, q.excluded)
	}
	order := "1.0*failures/runs DESC,failures DESC,origin,architecture,flavor,subpackage"
	switch q.filter {
	case "new":
		match += " AND result='failed' AND prior_result='built'"
	case "slower":
		match += " AND result='built' AND prior_result='built' AND prior_seconds>0 AND elapsed*4>=prior_seconds*5"
		order = "elapsed-prior_seconds DESC,architecture,origin,flavor,subpackage"
	case "failed":
		match += " AND failures>0"
	}
	// Keep the count, clamped page and both results in one read snapshot.
	query := `WITH ranked AS (
 SELECT architecture,origin,flavor,subpackage,name,result,elapsed,failure_phase,failure_class,failure_reason,
 CASE WHEN retained THEN pkgname||'.log' ELSE '' END AS log,
 row_number() OVER w AS rn,count(*) OVER g AS runs,sum(result='failed') OVER g AS failures,
 lead(name,1,'') OVER w AS prior,lead(result,1,'') OVER w AS prior_result,
 lead(elapsed,1,0) OVER w AS prior_seconds,
 lead(failure_phase||' '||failure_class||' '||failure_reason,1,'') OVER w AS prior_failure,
 lead(CASE WHEN retained THEN pkgname||'.log' ELSE '' END,1,'') OVER w AS prior_log
 FROM port_history WHERE ` + where + `
 WINDOW g AS (PARTITION BY architecture,origin,flavor,subpackage), w AS (g ORDER BY started_at DESC,name DESC,token DESC)
 ), matched AS MATERIALIZED (SELECT * FROM ranked WHERE ` + match + `),
 totals AS (SELECT count(*) AS n FROM matched)
 SELECT architecture,origin,flavor,subpackage,runs,failures,name,result,elapsed,failure_phase,failure_class,failure_reason,
 log,prior,prior_result,prior_seconds,prior_failure,prior_log,(SELECT n FROM totals)
 FROM matched ORDER BY ` + order + ` LIMIT ? OFFSET min(?,(SELECT (n-1)/? FROM totals))*?`
	rows, err := db.Query(query, append(args, q.size, q.page-1, q.size, q.size)...)
	if err != nil {
		return nil, 0, err
	}
	defer rows.Close()
	var result []Trend
	var total int
	for rows.Next() {
		t := Trend{Master: master}
		if err := rows.Scan(&t.Arch, &t.Origin, &t.Flavor, &t.Subpackage, &t.Runs, &t.Failures, &t.Latest, &t.Result, &t.Seconds,
			&t.Phase, &t.Class, &t.Reason, &t.CurrentFile, &t.Previous, &t.PriorResult, &t.PriorSeconds, &t.PriorFailure, &t.PreviousFile, &total); err != nil {
			return nil, 0, err
		}
		t.PriorFailure = strings.Join(strings.Fields(t.PriorFailure), " ")
		result = append(result, t)
	}
	return result, total, rows.Err()
}

func (s *Store) Trends(master, search, filter, onlyArch string) ([]Trend, error) {
	rows, _, err := s.TrendPage(master, search, filter, onlyArch, 1, math.MaxInt)
	return rows, err
}

// A global page only needs the leading page*size matches from each
// database. For a single master SQLite can skip straight to the window.
func (s *Store) TrendPage(master, search, filter, onlyArch string, page, size int) ([]Trend, int, error) {
	names, err := s.masters()
	if err != nil {
		return nil, 0, err
	}
	page, size = max(1, page), max(1, size)
	q := trendQuery{search: strings.ToLower(strings.TrimSpace(search)), filter: filter, arch: onlyArch, page: page, size: size}
	if onlyArch != "" {
		q.excluded, err = s.otherFailures(names, onlyArch)
		if err != nil {
			return nil, 0, err
		}
	}
	if master != "" {
		if !slices.Contains(names, master) {
			return []Trend{}, 0, nil
		}
		names = []string{master}
	}
	if len(names) > 1 {
		q.page, q.size = 1, min(page, math.MaxInt/size)*size
	}
	parts := make([][]Trend, len(names))
	totals := make([]int, len(names))
	errs := make([]error, len(names))
	parallelMasters(names, func(i int, m string) {
		parts[i], totals[i], errs[i] = s.trendWindow(m, q)
	})
	out := []Trend{}
	total := 0
	for i, part := range parts {
		if errs[i] != nil {
			return nil, 0, errs[i]
		}
		total += totals[i]
		out = append(out, part...)
	}
	if len(names) <= 1 || total == 0 {
		return out, total, nil
	}
	slices.SortStableFunc(out, func(a, b Trend) int {
		if filter == "slower" {
			return cmp.Compare(b.Seconds-b.PriorSeconds, a.Seconds-a.PriorSeconds)
		}
		return cmp.Or(cmp.Compare(b.Failures*a.Runs, a.Failures*b.Runs), cmp.Compare(b.Failures, a.Failures), cmp.Compare(a.Origin, b.Origin))
	})
	start := min(page-1, (total-1)/size) * size
	return out[start:min(start+size, len(out))], total, nil
}

// Attempt offsets are derived from the same confined log and phase rows.
// Attempt numbers are local to this package, even across interrupted runs.
func LogRange(phases []LogPhase, phase, attempt string) (int64, int64, bool) {
	if len(phases) == 0 || phase != "" && attempt != "" {
		return 0, 0, false
	}
	if attempt == "latest" {
		attempt = strconv.FormatInt(phases[len(phases)-1].Attempt, 10)
	}
	var start, end int64
	found := false
	for _, p := range phases {
		if phase != "" && strconv.FormatInt(p.ID, 10) == phase {
			return p.Start, p.End, true
		}
		if attempt != "" && strconv.FormatInt(p.Attempt, 10) == attempt {
			if !found {
				start = p.Start
				found = true
			}
			end = p.End
		}
	}
	return start, end, found
}

type Archive struct {
	Package string `json:"pkgname"`
	Version string `json:"version"`
	ABI     string `json:"abi,omitempty"`
	Digest  string `json:"digest,omitempty"`
	Size    *int64 `json:"size,omitempty"`
}

// PlannedPort describes the full resolution, including packages absent
// from the execution queue. Dependency names identify producers or archives.
type PlannedPort struct {
	Options    []string  `json:"options,omitempty"`
	Distfiles  []string  `json:"distfiles,omitempty"`
	Archives   []Archive `json:"archives,omitempty"`
	Producer   string    `json:"producer"`
	Package    string    `json:"pkgname"`
	Origin     string    `json:"origin"`
	Flavor     string    `json:"flavor"`
	Subpackage string    `json:"subpackage"`
	Action     string    `json:"action"`
	Reason     string    `json:"reason"`
	Build      []string  `json:"build_dependencies"`
	Runtime    []string  `json:"runtime_dependencies"`
}

func (s *Store) PlanPage(master, name, action, q string, page, size int) ([]PlannedPort, int, bool) {
	if size < 1 || size > 200 {
		return nil, 0, false
	}
	root, resolved, err := s.openBuild(master, name)
	if err != nil {
		return nil, 0, false
	}
	key := token(root)
	root.Close()
	if key == "" {
		return nil, 0, false
	}
	db := s.reader(master)
	if db == nil {
		return nil, 0, false
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, 0, false
	}
	defer tx.Rollback()
	var id int64
	if tx.QueryRow("SELECT id FROM builds WHERE name=? AND token=? AND deleting=0", resolved, key).Scan(&id) != nil {
		return nil, 0, false
	}
	where := " WHERE build_id=?"
	args := []any{id}
	if action != "" {
		where += " AND action=?"
		args = append(args, action)
	}
	if q = strings.ToLower(strings.TrimSpace(q)); q != "" {
		where += " AND instr(foldcase(origin||char(31)||flavor||char(31)||subpackage||char(31)||pkgname||char(31)||reason),?)"
		args = append(args, q)
	}
	var total int
	if tx.QueryRow("SELECT count(*) FROM plan_ports"+where, args...).Scan(&total) != nil {
		return nil, 0, false
	}
	start := (min(max(page, 1), max(1, (total+size-1)/size)) - 1) * size
	rows, err := tx.Query(`WITH visible AS (SELECT * FROM plan_ports`+where+` ORDER BY producer LIMIT ? OFFSET ?)
 SELECT v.producer,v.pkgname,v.origin,v.flavor,v.subpackage,v.action,v.reason,coalesce(e.kind,''),coalesce(e.dependency,'')
 FROM visible v LEFT JOIN plan_edges e USING(build_id,producer) ORDER BY v.producer,e.kind,e.dependency`, append(args, size, start)...)
	if err != nil {
		return nil, 0, false
	}
	defer rows.Close()
	ports := []PlannedPort{}
	for rows.Next() {
		var p PlannedPort
		var kind, dep string
		if rows.Scan(&p.Producer, &p.Package, &p.Origin, &p.Flavor, &p.Subpackage, &p.Action, &p.Reason, &kind, &dep) != nil {
			return nil, 0, false
		}
		if len(ports) == 0 || ports[len(ports)-1].Producer != p.Producer {
			ports = append(ports, p)
		}
		last := &ports[len(ports)-1]
		switch kind {
		case "build":
			last.Build = append(last.Build, dep)
		case "run":
			last.Runtime = append(last.Runtime, dep)
		}
	}
	if rows.Err() != nil || planMetadata(tx, id, ports) != nil {
		return nil, 0, false
	}
	return ports, total, true
}

// Restrict all child queries to the visible producers. Fetch each list
// separately so options, distfiles and subpackages never multiply rows.
func planMetadata(tx *sql.Tx, id int64, ports []PlannedPort) error {
	if len(ports) == 0 {
		return nil
	}
	byProducer := make(map[string]*PlannedPort, len(ports))
	args := []any{id}
	for i := range ports {
		byProducer[ports[i].Producer] = &ports[i]
		args = append(args, ports[i].Producer)
	}
	where := " WHERE build_id=? AND producer IN (?" + strings.Repeat(",?", len(ports)-1) + ")"
	for _, entry := range []struct {
		query string
		add   func(*PlannedPort, string)
	}{
		{"SELECT producer,value FROM plan_options", func(p *PlannedPort, v string) { p.Options = append(p.Options, v) }},
		{"SELECT producer,path FROM plan_distfiles", func(p *PlannedPort, v string) { p.Distfiles = append(p.Distfiles, v) }},
	} {
		rows, err := tx.Query(entry.query+where+" ORDER BY producer,ordinal", args...)
		if err != nil {
			return err
		}
		for rows.Next() {
			var name, v string
			if err = rows.Scan(&name, &v); err != nil {
				rows.Close()
				return err
			}
			entry.add(byProducer[name], v)
		}
		if err = rows.Err(); err != nil {
			return err
		}
	}
	rows, err := tx.Query(`SELECT p.producer,p.pkgname,p.version,p.abi,coalesce(a.digest,''),a.size
 FROM resolved_archives p LEFT JOIN artifacts a ON p.artifact_id=a.id`+where+" ORDER BY producer,p.pkgname", args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var v Archive
		if err = rows.Scan(&name, &v.Package, &v.Version, &v.ABI, &v.Digest, &v.Size); err != nil {
			return err
		}
		p := byProducer[name]
		p.Archives = append(p.Archives, v)
	}
	return rows.Err()
}
