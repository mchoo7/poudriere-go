package engine

import (
	"bytes"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"reflect"
	"strings"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/storage"
)

func (j *journal) offset(pkg string) int64 {
	_, name := j.graph.tasks[pkg].Display()
	st, err := j.r.Lstat("logs/" + name + ".log")
	if err == nil && st.Mode().IsRegular() {
		return st.Size()
	}
	return 0
}

func record(o Outcome) storage.Result {
	return storage.Result{FailureReason: o.FailureReason, Producer: o.Package, Kind: o.Result, Detail: o.Detail, Elapsed: o.Elapsed, Ready: o.PackageReady, Available: o.available()}
}

// Import older Go journals once. The shell importer validates the original
// identity and results a second time after repository preparation.
func (j *journal) importResults(master string, encoded []byte) (*LegacyBuild, error) {
	c := j.run
	data, err := j.r.ReadFile(".plan.json")
	if os.IsNotExist(err) {
		old, err := readLegacy(j.r, c, master, j.graph)
		if err != nil {
			return nil, err
		}
		if c.Original != nil && !reflect.DeepEqual(old, c.Original) {
			return nil, errors.New("original build changed during repository preparation")
		}
		return old, nil
	}
	if err != nil {
		return nil, err
	}
	var plan manifest
	if json.Unmarshal(data, &plan) != nil || plan.Name != c.Name || plan.Master != master {
		return nil, errors.New("invalid saved build plan")
	}
	have, _ := json.Marshal(plan.Tasks)
	if !bytes.Equal(have, encoded) {
		return nil, errors.New("saved build plan differs, use another -B name")
	}
	saved := plan.Imported
	if saved == nil {
		saved = map[string]Outcome{}
	}
	for key := range j.graph.tasks {
		if _, ok := saved[key]; ok {
			continue
		}
		data, e := j.r.ReadFile(".results/" + key)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return nil, e
		}
		var o Outcome
		if json.Unmarshal(data, &o) != nil || o.Package != key {
			return nil, fmt.Errorf("invalid saved outcome for %s", key)
		}
		saved[key] = o
	}
	old := &LegacyBuild{Started: plan.Started, Results: saved}
	for _, key := range j.graph.order {
		if _, ok := saved[key]; ok {
			old.order = append(old.order, key)
		}
	}
	if len(old.order) != len(saved) {
		return nil, errors.New("unknown job in imported results")
	}
	return old, nil
}

// Write the candidate token before committing the plan. A restart can
// associate the two even when the process died before the final rename.
const pendingMarker = storage.Marker + ".pending"

func (j *journal) begin(master string, fresh bool, overlays string, jobs []storage.Job) ([]Outcome, error) {
	c := j.run
	encoded, err := json.Marshal(j.graph.tasks)
	if err != nil {
		return nil, err
	}
	p := storage.Plan{Name: c.Name, Jail: c.Jail, Tree: c.Tree, Set: c.Set, Workers: c.Workers, Dry: c.Dry, Tracking: c.TrackRemaining,
		Started: c.Started.Unix(), Hash: fmt.Sprintf("%x", sha256.Sum256(encoded)), GitHash: c.GitHash, Dirty: c.GitDirty, Overlays: overlays, Jobs: jobs, Fresh: fresh}
	p.Inputs = c.Inputs
	p.ABI, p.StagedToken = c.Repository.ABI, c.Repository.StagedToken
	if c.planning != nil {
		p.PlanningRun = c.planning.id
	}
	p.Resolved = j.resolution()
	p.LegacyHash = p.Hash
	full := c.FullPlan
	if full == nil {
		full = j.graph
	}
	h := sha256.New()
	err = json.NewEncoder(h).Encode([]any{c.Inputs, c.Overlays, c.GitHash, c.GitDirty, full.tasks, p.LegacyHash})
	if err != nil {
		return nil, err
	}
	p.Hash = fmt.Sprintf("%x", h.Sum(nil))
	if p.Environment == "" {
		p.Environment = "native"
	}
	var imported []storage.Result
	if !fresh {
		token, e := j.r.ReadFile(storage.Marker)
		if os.IsNotExist(e) {
			if pending, err := j.r.ReadFile(pendingMarker); err == nil {
				var exists bool
				if err = j.db.QueryRow("SELECT EXISTS(SELECT 1 FROM builds WHERE token=? AND name=?)", strings.TrimSpace(string(pending)), c.Name).Scan(&exists); err != nil {
					return nil, err
				}
				if exists {
					if err = j.r.Rename(pendingMarker, storage.Marker); err != nil {
						return nil, err
					}
					token, e = pending, nil
				} else if _, err = j.r.Lstat(".poudriere.mastername"); os.IsNotExist(err) {
					if _, err = j.r.Lstat(".plan.json"); os.IsNotExist(err) {
						p.Fresh = true
					}
				}
			} else if !os.IsNotExist(err) {
				return nil, err
			}
		}
		switch {
		case e == nil:
			p.Token = strings.TrimSpace(string(token))
			if len(p.Token) != 32 {
				return nil, errors.New("invalid build database marker")
			}
			p.Existing = true
		case p.Fresh:
		case os.IsNotExist(e):
			saved, e := j.importResults(master, encoded)
			if e != nil {
				return nil, e
			}
			p.Started = saved.Started
			for _, key := range saved.order {
				o := saved.Results[key]
				if key != o.Package {
					return nil, errors.New("invalid imported outcome")
				}
				item, e := j.collect(o)
				if e != nil {
					return nil, e
				}
				imported = append(imported, item)
			}
		default:
			return nil, e
		}
	}
	if p.Token == "" {
		var nonce [16]byte
		if _, err = rand.Read(nonce[:]); err != nil {
			return nil, err
		}
		p.Token = fmt.Sprintf("%x", nonce)
		if err = writeAtomic(j.r, pendingMarker, []byte(p.Token+"\n")); err != nil {
			return nil, err
		}
		if err = syncRoot(j.r); err != nil {
			return nil, err
		}
	} else {
		if err = sealLogs(j.db, j.r, p.Token); err != nil {
			return nil, err
		}
		sums, e := j.db.Archives(p)
		if e != nil {
			return nil, e
		}
		for key, want := range sums {
			if c.Repository.Verify == nil {
				return nil, errors.New("cannot resume without the staged repository")
			}
			task, ok := j.graph.tasks[key]
			if !ok {
				return nil, errors.New("unknown package in saved plan")
			}
			got, e := c.Repository.Verify(task)
			if e != nil {
				return nil, e
			}
			if !maps.EqualFunc(got, want, func(a Artifact, digest string) bool { return a.Digest == digest }) {
				return nil, fmt.Errorf("staged package changed for %s, use another -B name", key)
			}
		}
	}
	run, saved, err := j.db.Start(p, imported)
	if err != nil {
		return nil, err
	}
	j.session = run
	if c.planning != nil {
		c.planning.attached = true
	}
	if p.Existing && !p.Dry && c.Repository.DiscardOutput != nil {
		interrupted, e := run.InterruptedOutputs()
		if e != nil {
			return nil, e
		}
		for pkg, names := range interrupted {
			task, ok := j.graph.tasks[pkg]
			if !ok {
				return nil, fmt.Errorf("unknown interrupted job %q", pkg)
			}
			if e = c.Repository.DiscardOutput(task, names); e != nil {
				return nil, e
			}
		}
	}
	j.run.Started = time.Unix(run.Started, 0)
	if !p.Existing {
		if err = j.r.Rename(pendingMarker, storage.Marker); err != nil {
			return nil, err
		}
	}
	if err = syncRoot(j.r); err != nil {
		return nil, err
	}
	out := make([]Outcome, 0, len(saved))
	for _, item := range saved {
		out = append(out, Outcome{Package: item.Producer, Result: item.Kind, Detail: item.Detail, PackageReady: item.Ready, Elapsed: item.Elapsed})
	}
	return out, nil
}

// Install only a directory that already contains a durable candidate token.
// A crash before rename cannot turn a new build into an unmanaged log tree.
func newBuild(parent *os.Root, name string) error {
	if _, err := parent.Lstat(name); err == nil {
		return os.ErrExist
	} else if !os.IsNotExist(err) {
		return err
	}
	var nonce [16]byte
	if _, err := rand.Read(nonce[:]); err != nil {
		return err
	}
	tmp := fmt.Sprintf(".init-%x", nonce)
	if err := parent.Mkdir(tmp, 0755); err != nil {
		return err
	}
	defer parent.RemoveAll(tmp)
	r, err := parent.OpenRoot(tmp)
	if err != nil {
		return err
	}
	defer r.Close()
	if err = writeAtomic(r, pendingMarker, []byte(fmt.Sprintf("%x\n", nonce))); err != nil {
		return err
	}
	if err = syncRoot(r); err != nil {
		return err
	}
	if err = parent.Rename(tmp, name); err != nil {
		return err
	}
	return syncRoot(parent)
}

func syncRoot(root *os.Root) error {
	f, err := root.Open(".")
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

func (j *journal) resolution() []storage.Job {
	full := j.run.FullPlan
	if full == nil {
		return nil
	}
	jobs := make([]storage.Job, 0, len(full.tasks))
	for _, key := range full.order {
		t := full.tasks[key]
		origin, pkg := t.Display()
		base, _, _ := strings.Cut(origin, "~")
		base, flavor, _ := strings.Cut(base, "@")
		action, reason := "scheduled", t.RequiredBy
		if _, queued := j.graph.tasks[key]; !queued {
			action = "trimmed"
			if j.run.Repository.Reused[key] {
				action = "reused"
			}
		} else if j.run.Repository.RebuildReason[key] != "" {
			reason = j.run.Repository.RebuildReason[key]
		}
		jobs = append(jobs, storage.Job{Options: t.Options, Distfiles: t.Distfiles, Outputs: t.Archives(), Producer: key, Origin: base, Flavor: flavor, Subpackage: t.Subpackage, Package: pkg, Inputs: t.Inputs, Action: action, Reason: reason, BuildDeps: t.Deps, Runtime: t.Runtime})
	}
	return jobs
}

// PackageRecord separates searchable metadata from the less common
// ports fields that the next repository comparison must round-trip.
func (t Task) PackageRecord() (storage.Package, error) {
	p := storage.Package{Origin: t.Origin, Inputs: t.Inputs, Build: t.Deps, Runtime: t.Runtime, Options: t.Options}
	_, p.Flavor, _ = strings.Cut(t.Origin, "@")
	if p.Flavor == "" {
		p.Flavor = t.DefaultFlavor
	}
	t.Package, t.Origin, t.Inputs = "", "", ""
	t.Deps, t.Runtime, t.Options = nil, nil, nil
	var err error
	p.Attributes, err = json.Marshal(t)
	return p, err
}

func (j *journal) collect(o Outcome) (storage.Result, error) {
	item := record(o)
	if j.run.Repository.Verify == nil || !(o.available() || o.LostCompletion()) {
		return item, nil
	}
	task := j.graph.tasks[o.Package]
	artifacts, err := j.run.Repository.Verify(task)
	if err != nil || len(artifacts) == 0 {
		return item, err
	}
	item.Digests = make(map[string]string, len(artifacts))
	item.Sizes = make(map[string]int64, len(artifacts))
	for name, a := range artifacts {
		item.Digests[name], item.Sizes[name] = a.Digest, a.Size
	}
	// Incremental scheduling trims satisfied edges. Record the original
	// dependencies for the next build, including already-reused inputs.
	if full := j.run.FullPlan; full != nil {
		task = full.tasks[o.Package]
	}
	info, err := task.PackageRecord()
	if err != nil {
		return item, err
	}
	info.ABI = j.run.Repository.ABI
	item.Packages = make(map[string]storage.Package, len(item.Digests))
	for name, digest := range item.Digests {
		p := info
		if j.run.Repository.PackageInfo != nil {
			j.run.Repository.PackageInfo(name, digest, &p)
		}
		item.Packages[name] = p
	}
	return item, nil
}

// Recovery runs after the worker jails have been reclaimed. Their log
// lengths are stable now, including for attempts that will never be retried.
func sealLogs(db *storage.DB, root *os.Root, token string) error {
	rows, err := db.Query(`SELECT l.attempt_id,l.path FROM logs l JOIN job_attempts a ON a.id=l.attempt_id
 JOIN jobs j ON a.job_id=j.id JOIN builds b ON j.build_id=b.id WHERE b.token=? AND l.end_offset IS NULL`, token)
	if err != nil {
		return err
	}
	defer rows.Close()
	ends := map[int64]int64{}
	for rows.Next() {
		var id int64
		var path string
		if err = rows.Scan(&id, &path); err != nil {
			return err
		}
		st, e := root.Lstat(path)
		if e == nil && st.Mode().IsRegular() {
			ends[id] = st.Size()
		} else if os.IsNotExist(e) {
			ends[id] = 0
		} else if e != nil {
			return e
		}
	}
	if err = rows.Err(); err != nil || len(ends) == 0 {
		return err
	}
	return db.Update(func(tx *sql.Tx) error {
		for id, end := range ends {
			for _, table := range []string{"logs", "job_phases"} {
				if _, e := tx.Exec("UPDATE "+table+" SET end_offset=max(start_offset,?) WHERE attempt_id=? AND end_offset IS NULL", end, id); e != nil {
					return e
				}
			}
		}
		return nil
	})
}

func repairProjection(db *storage.DB, r *os.Root, master, name, token string) error {
	files, err := db.ProjectedResults(name, token)
	if err != nil {
		return err
	}
	var jail, tree, set, started, overlays, hash, dirty string
	if err = db.QueryRow("SELECT jail,tree,set_name,started_at,overlays,git_hash,git_dirty FROM builds WHERE token=?", token).Scan(&jail, &tree, &set, &started, &overlays, &hash, &dirty); err != nil {
		return err
	}
	if hash != "" {
		files["git_hash"] = hash + "\n"
		files["git_dirty"] = dirty + "\n"
	}
	for k, v := range map[string]string{"overlays": overlays, "mastername": master, "buildname": name, "jailname": jail, "ptname": tree, "setname": set, "started": started} {
		files[k] = v + "\n"
	}
	for k, v := range files {
		if err = writeAtomic(r, ".poudriere."+k, []byte(v)); err != nil {
			return err
		}
	}
	for _, cat := range []string{"built", "failed", "fetched", "ignored"} {
		dir := cat
		if cat == "failed" {
			dir = "errors"
		}
		if err = r.MkdirAll("logs/"+dir, 0755); err != nil {
			return err
		}
		for line := range strings.Lines(files["ports."+cat]) {
			fields := strings.Fields(line)
			if len(fields) < 2 || !build.Valid(fields[1]) {
				continue
			}
			log := fields[1] + ".log"
			if st, e := r.Lstat("logs/" + log); e == nil && st.Mode().IsRegular() {
				if err = point(r, "logs/"+dir+"/"+log, "../"+log); err != nil {
					return err
				}
			}
		}
	}
	return syncRoot(r)
}
