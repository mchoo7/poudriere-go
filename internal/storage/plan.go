package storage

import (
	"database/sql"
	"fmt"
	"strings"
)

// Inputs records non-secret registration details and the digest of the
// effective build settings. Scheduling knobs may change between runs.
type Inputs struct {
	// Compare independently to keep hashes of pre-upgrade plans valid.
	Policy                                                                              string `json:"-"`
	Environment, Architecture, JailVersion, JailMethod, TreeMethod, JailPath, PortsPath string
	Requested                                                                           []string
	All                                                                                 bool
}

func (r *Run) resolution(tx *sql.Tx, p Plan) error {
	_, err := tx.Exec(`UPDATE builds SET policy_hash=?,environment=?,architecture=?,jail_version=?,jail_method=?,tree_method=?,jail_path=?,ports_path=?,all_ports=? WHERE id=?`,
		p.Policy, p.Environment, p.Architecture, p.JailVersion, p.JailMethod, p.TreeMethod, p.JailPath, p.PortsPath, p.All, r.BuildID)
	if err != nil {
		return err
	}
	for i, origin := range p.Requested {
		if _, err = tx.Exec("INSERT INTO requested_origins VALUES(?,?,?)", r.BuildID, i, origin); err != nil {
			return err
		}
	}
	ports, err := tx.Prepare("INSERT INTO plan_ports VALUES(?,?,?,?,?,?,?,?,?)")
	if err != nil {
		return err
	}
	defer ports.Close()
	edges, err := tx.Prepare("INSERT OR IGNORE INTO plan_edges VALUES(?,?,?,?)")
	if err != nil {
		return err
	}
	defer edges.Close()
	all := p.Resolved
	if all == nil {
		all = p.Jobs
	}
	for _, j := range all {
		action := j.Action
		if action == "" {
			action = "scheduled"
		}
		if _, err = ports.Exec(r.BuildID, j.Producer, j.Origin, j.Flavor, j.Subpackage, j.Package, j.Inputs, action, j.Reason); err != nil {
			return err
		}
		for _, dep := range j.BuildDeps {
			if _, err = edges.Exec(r.BuildID, j.Producer, dep, "build"); err != nil {
				return err
			}
		}
		for _, dep := range j.Runtime {
			if _, err = edges.Exec(r.BuildID, j.Producer, dep, "run"); err != nil {
				return err
			}
		}
	}
	return nil
}

// Artifact assigns one identity to the same bytes across repository generations.
// Older inventories can lack a size until their next verification.
func Artifact(tx *sql.Tx, name, digest string, size *int64) (int64, error) {
	var id int64
	err := tx.QueryRow(`INSERT INTO artifacts(pkgname,digest,version,size) VALUES(?,?,?,?)
 ON CONFLICT(pkgname,digest) DO UPDATE SET size=coalesce(artifacts.size,excluded.size)
 RETURNING id`, name, digest, Version(name), size).Scan(&id)
	return id, err
}

func (r *Run) output(tx *sql.Tx, writer *PackageWriter, id int64, o Result, name, digest string) error {
	if digest == "" {
		return fmt.Errorf("empty digest for %s", name)
	}
	var size *int64
	if n, ok := o.Sizes[name]; ok {
		size = &n
	}
	artifact, err := Artifact(tx, name, digest, size)
	if err != nil {
		return err
	}
	var pkgID sql.NullInt64
	if writer != nil {
		p, ok := o.Packages[name]
		if !ok {
			return fmt.Errorf("missing package metadata for %s", name)
		}
		pkgID.Int64, err = writer.Add(name, digest, sql.NullInt64{Int64: artifact, Valid: true}, p)
		if err != nil {
			return err
		}
		pkgID.Valid = true
	}
	res, err := tx.Exec("UPDATE job_outputs SET digest=?,artifact_id=?,package_id=?,available=1 WHERE job_id=? AND pkgname=?", digest, artifact, pkgID, id, name)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != 1 {
		return fmt.Errorf("unexpected output %s", name)
	}
	_, err = tx.Exec(`UPDATE publication_intents SET state='verified',digest=?,size=? WHERE pkgname=? AND
 attempt_id=(SELECT id FROM job_attempts WHERE job_id=? AND run_id=?)`, digest, size, name, id, r.ID)
	return err
}

func (r *Run) ready(tx *sql.Tx, dep int64) error {
	q := `UPDATE jobs SET state='ready' WHERE build_id=? AND state='pending'`
	args := []any{r.BuildID}
	if dep != 0 {
		q += ` AND id IN (SELECT job_id FROM job_dependencies WHERE dependency_id=? AND kind='build')`
		args = append(args, dep)
	}
	_, err := tx.Exec(q+` AND NOT EXISTS(SELECT 1 FROM job_dependencies e JOIN jobs j ON j.id=e.dependency_id
 WHERE e.job_id=jobs.id AND e.kind='build' AND j.result='queued')`, args...)
	return err
}

// ProjectedResults returns the exact legacy rows in commit order. A lost
// worker acknowledgment can legitimately produce both a built and a failed row.
func (d *DB) ProjectedResults(name, token string) (map[string]string, error) {
	rows, err := d.Query(`SELECT j.origin,j.flavor,j.pkgname,j.result,j.detail,j.elapsed,coalesce(dep.pkgname,'')
 FROM builds b JOIN jobs j ON j.build_id=b.id LEFT JOIN jobs dep ON dep.id=j.blocked_by
 WHERE b.name=? AND b.token=? AND j.result<>'queued' ORDER BY j.ordinal`, name, token)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string]*strings.Builder{}
	for _, k := range []string{"built", "failed", "skipped", "fetched", "ignored", "inspected"} {
		out[k] = new(strings.Builder)
	}
	for rows.Next() {
		var origin, flavor, pkg, k, detail, blocked string
		var elapsed int
		if err = rows.Scan(&origin, &flavor, &pkg, &k, &detail, &elapsed, &blocked); err != nil {
			return nil, err
		}
		if flavor != "" {
			origin += "@" + flavor
		}
		if out[k] == nil {
			return nil, fmt.Errorf("invalid outcome %q", k)
		}
		detail = strings.NewReplacer("\n", " ", "\r", " ").Replace(detail)
		switch k {
		case "built", "failed":
			if k == "failed" && strings.HasPrefix(detail, "build_port_done ") {
				fmt.Fprintln(out["built"], origin, pkg, elapsed)
			}
			detail = strings.TrimSpace(fmt.Sprintf("%s %d", detail, elapsed))
		case "skipped":
			detail = blocked
		case "fetched":
			fmt.Fprintln(out[k], origin, pkg)
			continue
		}
		fmt.Fprintln(out[k], origin, pkg, detail)
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	files := map[string]string{}
	for k, v := range out {
		files["ports."+k] = v.String()
	}
	stats, err := d.Query("SELECT kind,n FROM build_stats JOIN builds ON builds.id=build_id WHERE token=?", token)
	if err != nil {
		return nil, err
	}
	defer stats.Close()
	for stats.Next() {
		var k, n string
		if err = stats.Scan(&k, &n); err != nil {
			return nil, err
		}
		files["stats_"+k] = n + "\n"
	}
	if err = stats.Err(); err != nil {
		return nil, err
	}
	var id int64
	var tracking bool
	if err = d.QueryRow("SELECT id,tracking FROM builds WHERE name=? AND token=?", name, token).Scan(&id, &tracking); err != nil {
		return nil, err
	}
	var queued, toBuild strings.Builder
	complete := true
	err = Queue(d, id, func(item QueueItem) {
		origin := item.Origin
		if item.Flavor != "" {
			origin += "@" + item.Flavor
		}
		line := origin + " " + item.Package + " " + item.Reason + "\n"
		queued.WriteString(line)
		if item.ToBuild.Bool {
			toBuild.WriteString(line)
		}
		complete = complete && item.ToBuild.Valid
	})
	if err != nil {
		return nil, err
	}
	files["ports.queued"] = queued.String()
	if complete {
		files["ports.tobuild"] = toBuild.String()
	}
	if tracking {
		var remaining strings.Builder
		if err = Remaining(d, id, func(pkg, status string) { fmt.Fprintln(&remaining, pkg, status) }); err != nil {
			return nil, err
		}
		files["ports.remaining"] = remaining.String()
	}
	return files, nil
}

// Preview records the ignore/skip decisions visible in a dry run. These are
// projections, never terminal decisions for the next real invocation.
func (r *Run) Preview(results []Result) error {
	if len(results) == 0 {
		return nil
	}
	return r.db.Update(func(tx *sql.Tx) error {
		for _, o := range results {
			if err := r.complete(tx, o); err != nil {
				return err
			}
			if _, err := tx.Exec("UPDATE jobs SET state='preview' WHERE id=?", r.ids[o.Producer]); err != nil {
				return err
			}
		}
		return nil
	})
}

func resetPreview(tx *sql.Tx, id int64) error {
	for _, q := range []string{
		"UPDATE jobs SET result='queued',state='pending',detail='',blocked_by=NULL,ordinal=queue_order,search=foldcase(pkgname||char(31)||origin||char(31)||flavor||char(31)||reason) WHERE build_id=? AND state='preview'",
		"UPDATE jobs SET impact=(SELECT count(*) FROM jobs d WHERE d.blocked_by=jobs.id) WHERE build_id=? AND impact>0",
		"UPDATE build_stats SET n=(SELECT count(*) FROM jobs j WHERE j.build_id=build_stats.build_id AND j.result=build_stats.kind) WHERE build_id=? AND kind IN ('skipped','ignored')",
	} {
		if _, err := tx.Exec(q, id); err != nil {
			return err
		}
	}
	return nil
}

// InterruptedOutputs returns only uncommitted outputs of the validated
// plan. A later committed attempt always supersedes an abandoned intent.
func (r *Run) InterruptedOutputs() (map[string][]string, error) {
	rows, err := r.db.Query(`SELECT DISTINCT j.producer,i.pkgname FROM jobs j JOIN job_attempts a ON a.job_id=j.id
 JOIN publication_intents i ON i.attempt_id=a.id
 WHERE j.build_id=? AND j.result='queued' AND i.state='interrupted'`, r.BuildID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]string{}
	for rows.Next() {
		var pkg, name string
		if err = rows.Scan(&pkg, &name); err != nil {
			return nil, err
		}
		out[pkg] = append(out[pkg], name)
	}
	return out, rows.Err()
}

// Exported acknowledges the final legacy projection after the status,
// links and reports have all been installed.
func (d *DB) Exported(token string) error {
	_, err := d.Exec("UPDATE builds SET export_pending=0 WHERE token=? AND ended_at IS NOT NULL", token)
	return err
}

// Record inputs even when the cross-build query cache is disabled. A
// resumed v3/v4 plan can supply these fields after its hash is checked.
func (r *Run) metadata(tx *sql.Tx, p Plan) error {
	if p.Hash == Unresolved {
		return nil
	}
	var generation int64
	if p.StagedToken != "" && !p.Dry {
		err := tx.QueryRow(`UPDATE repository_generations SET build_token=?
 WHERE token=? AND name=? AND state='staged' AND (build_token IS NULL OR build_token=?) RETURNING id`,
			p.Token, p.StagedToken, ".real_"+p.Name, p.Token).Scan(&generation)
		if err != nil {
			return fmt.Errorf("staged generation does not match build %s: %w", p.Name, err)
		}
	}
	var saved bool
	if err := tx.QueryRow("SELECT metadata_saved FROM builds WHERE id=?", r.BuildID).Scan(&saved); err != nil {
		return err
	}
	if saved {
		return nil
	}
	opt, err := tx.Prepare("INSERT INTO plan_options VALUES(?,?,?,?)")
	if err != nil {
		return err
	}
	defer opt.Close()
	dist, err := tx.Prepare("INSERT INTO plan_distfiles VALUES(?,?,?,?)")
	if err != nil {
		return err
	}
	defer dist.Close()
	archive, err := tx.Prepare(`INSERT OR REPLACE INTO plan_archives VALUES(?1,?2,?3,?4,
 CASE WHEN ?5>0 THEN (SELECT p.artifact_id FROM generation_packages g JOIN packages p ON p.id=g.package_id WHERE g.generation_id=?5 AND g.pkgname=?3) END)`)
	if err != nil {
		return err
	}
	defer archive.Close()
	ports := p.Resolved
	if ports == nil {
		ports = p.Jobs
	}
	for _, job := range ports {
		for i, v := range job.Options {
			if _, err = opt.Exec(r.BuildID, job.Producer, i, v); err != nil {
				return err
			}
		}
		for i, path := range job.Distfiles {
			if _, err = dist.Exec(r.BuildID, job.Producer, i, path); err != nil {
				return err
			}
		}
		outputs := job.Outputs
		if len(outputs) == 0 {
			outputs = []string{job.Package}
		}
		var source int64
		if job.Action == "reused" {
			source = generation
		}
		for _, pkg := range outputs {
			if _, err = archive.Exec(r.BuildID, job.Producer, pkg, Version(pkg), source); err != nil {
				return err
			}
		}
	}
	_, err = tx.Exec("UPDATE builds SET package_abi=?,metadata_saved=1 WHERE id=?", p.ABI, r.BuildID)
	return err
}
