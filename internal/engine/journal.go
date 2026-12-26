package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/storage"
)

type Run struct {
	ABI, StagedToken   string
	planning           *planning
	Inputs             storage.Inputs
	Reused             map[string]bool
	RebuildReason      map[string]string
	PackageInfo        func(name, digest string, info *storage.Package)
	OutputSizes        func(Task) (map[string]int64, error)
	RecoverPublication func(name, token string) (bool, error)
	DiscardOutput      func(Task, []string) error
	Archives           func(Task) (map[string]string, error)
	// Optional fault injection used by the queue race regressions.
	RunnerEnterDelay, RunnerExitDelay, QueueReadDelay time.Duration
	LogsForIgnored                                    bool
	Started                                           time.Time
	JSONInterval                                      time.Duration
	DisableJSON                                       bool
	FullPlan                                          *Graph
	Original                                          *LegacyBuild
	BoostValue                                        int
	GitHash, GitDirty                                 string
	TrackRemaining, ClassifyFailure                   bool
	Progress                                          func(id int, t Task, outcome Outcome)
	Dry                                               bool
	Overlays                                          []string
	Report                                            func(io.Writer) error
	Exclusive, Boost                                  []string
	TimestampLogs                                     bool
	Root                                              string
	Jail, Tree, Set, Name                             string
	Workers                                           int
	StartBuilders                                     func(context.Context, int) error
	// CloseBuilders runs after every dispatched job has returned, including
	// cancellation and infrastructure failures, before repository publication.
	CloseBuilders func() error
	// Finalize runs after the workers drain, before marking a run complete.
	Finalize            func(context.Context, map[string]bool) error
	Testport            bool
	SkipCommitOnFailure bool
	NoCommit            bool // -NN leaves packages staged and latest-done unchanged
	Hook                Hook
}

// Hook receives the original hook name, builder number (zero for a bulk
// event), and positional arguments. Builder callbacks can run concurrently.
type Hook func(string, int, ...string) error

func (h Hook) Call(name string, id int, args ...string) error {
	if h == nil {
		return nil
	}
	return h(name, id, args...)
}

type manifest struct {
	Master, Name string
	Tasks        map[string]Task
	Imported     map[string]Outcome `json:",omitempty"`
	Started      int64
}

type journal struct {
	db       *storage.DB
	session  *storage.Run
	priority map[string]int
	active   map[string]bool
	r        *os.Root
	graph    *Graph
	done     map[string]Outcome
	counts   map[string]int
	run      Run
}

func writeAtomic(r *os.Root, path string, data []byte) error {
	return replaceFile(r, path, data, true)
}

func replaceFile(r *os.Root, path string, data []byte, durable bool) error {
	tmp := path + ".tmp%"
	_ = r.Remove(tmp)
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	defer r.Remove(tmp)
	_, err = f.Write(data)
	if durable && err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return r.Rename(tmp, path)
}

func (j *journal) put(field, value string) error {
	path := ".poudriere." + field
	if field == "status" || strings.HasPrefix(field, "status.") {
		// The original status command measures elapsed time using the birth
		// time and mtime of this append-only file. Keep its inode on resume.
		f, err := j.r.OpenFile(path+".journal%", os.O_APPEND|os.O_CREATE|os.O_WRONLY|syscall.O_NOFOLLOW, 0644)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintf(f, "%d:%s\n", time.Now().Unix(), value)
		if e := f.Close(); err == nil {
			err = e
		}
		if err != nil {
			return err
		}
	}
	return replaceFile(j.r, path, []byte(value+"\n"), j.session == nil)
}

func (j *journal) start(id int, t Task, now int64) error {
	origin, pkg := t.Display()
	if err := j.session.BeginJob(t.Package, id, "logs/"+pkg+".log", j.offset(t.Package), now); err != nil {
		return err
	}
	j.active[t.Package] = true
	if err := j.remaining(); err != nil {
		return err
	}
	if j.run.Progress != nil {
		j.run.Progress(id, t, Outcome{})
	}
	return j.put(fmt.Sprintf("status.%02d", id), fmt.Sprintf("starting:%s:%s:%d:%d", origin, pkg, now, now))
}

func (j *journal) idle(id int) error { return j.put(fmt.Sprintf("status.%02d", id), "idle:") }

func (j *journal) log(pkg string) (*os.File, error) {
	_, pkg = j.graph.tasks[pkg].Display()
	name := "logs/" + pkg + ".log"
	f, err := j.r.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0644)
	if err != nil {
		return nil, err
	}
	if err := j.indexLog(pkg, name); err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

// Each index is a hard link so a live viewer can follow a package even
// while latest is changing. Keep both paths confined to the log root.
func (j *journal) indexLog(pkg, name string) error {
	master := j.run.Jail + "-" + j.run.Tree
	if j.run.Set != "" {
		master += "-" + j.run.Set
	}
	root, err := os.OpenRoot(j.run.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	// logclean holds an exclusive lock on this directory while pruning
	// both indexes. Allow independent builders to link logs concurrently.
	dir, err := root.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	if err := syscall.Flock(int(dir.Fd()), syscall.LOCK_SH); err != nil {
		return err
	}
	paths := []string{filepath.Join(master, "latest-per-pkg", pkg+".log")}
	if i := strings.LastIndexByte(pkg, '-'); i > 0 && build.Valid(pkg[:i]) && build.Valid(pkg[i+1:]) {
		paths = append(paths, filepath.Join("latest-per-pkg", pkg[:i], pkg[i+1:], master+".log"))
	}
	src := filepath.Join(master, j.run.Name, name)
	for _, dst := range paths {
		if err := root.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		if st, e := root.Lstat(dst); e == nil {
			if log, e := root.Lstat(src); e == nil && os.SameFile(st, log) {
				continue
			}
		}
		tmp := dst + ".tmp%"
		_ = root.Remove(tmp)
		if err := root.Link(src, tmp); err != nil {
			return err
		}
		if err := root.Rename(tmp, dst); err != nil {
			_ = root.Remove(tmp)
			return err
		}
	}
	return nil
}

// Commit before releasing dependents or publishing compatibility files.
func (j *journal) commit(o Outcome, id int) error {
	item, err := j.collect(o)
	if err != nil {
		return err
	}
	if err := j.session.Commit(item, j.offset(o.Package)); err != nil {
		return err
	}
	delete(j.active, o.Package)
	if o.Result == "ignored" && j.run.LogsForIgnored {
		file, e := j.log(o.Package)
		if e != nil {
			return e
		}
		_, e = fmt.Fprintf(file, "=======================<phase: check-sanity >=========================\nIgnoring: %s\n", o.Detail)
		if e = errors.Join(e, logTrailer(file, j.graph.tasks[o.Package], o.Result, 0), file.Close()); e != nil {
			return e
		}
	}
	if err := j.project(o); err != nil {
		return err
	}
	if err := j.remaining(); err != nil {
		return err
	}
	if o.lostCompletion() {
		if err := j.put("stats_built", strconv.Itoa(j.counts["built"])); err != nil {
			return err
		}
	}
	if err := j.put("stats_"+o.Result, strconv.Itoa(j.counts[o.Result])); err != nil {
		return err
	}
	if j.run.Progress != nil {
		j.run.Progress(id, j.graph.tasks[o.Package], o)
	}
	_, pkg := j.graph.tasks[o.Package].Display()
	origin, _, _ := strings.Cut(j.graph.tasks[o.Package].Origin, "@")
	switch o.Result {
	case "built":
		return j.run.Hook.Call("pkgbuild", id, "success", origin, pkg)
	case "failed":
		failure := "logs/errors/" + pkg + ".log"
		phase, _, _ := strings.Cut(o.Detail, " ")
		return j.run.Hook.Call("pkgbuild", id, "failed", origin, pkg, phase, filepath.Join(j.r.Name(), failure))
	case "skipped":
		blockedBy, _, _ := strings.Cut(j.graph.tasks[o.Detail].Origin, "@")
		return j.run.Hook.Call("pkgbuild", id, "skipped", origin, pkg, blockedBy)
	case "fetched", "inspected":
		return nil
	default:
		return j.run.Hook.Call("pkgbuild", id, o.Result, origin, pkg, o.Detail)
	}
}

func (j *journal) project(o Outcome) error {
	// A builder can die after publishing its archive and built log but
	// before acknowledging completion. Preserve both legacy records on
	// replay while keeping the failure authoritative for the scheduler.
	if o.lostCompletion() {
		if err := j.project(Outcome{Package: o.Package, Result: "built", Elapsed: o.Elapsed}); err != nil {
			return err
		}
	}
	detail := strings.NewReplacer("\n", " ", "\r", " ").Replace(o.Detail)
	switch o.Result {
	case "built", "failed":
		detail = strings.TrimSpace(detail + " " + strconv.Itoa(o.Elapsed))
	case "ignored", "inspected", "fetched":
	case "skipped":
		if dep, ok := j.graph.tasks[o.Detail]; ok {
			_, detail = dep.Display()
		}
	default:
		return fmt.Errorf("invalid persisted result for %s", o.Package)
	}
	f, err := j.r.OpenFile(".poudriere.ports."+o.Result, os.O_CREATE|os.O_WRONLY|os.O_APPEND|syscall.O_NOFOLLOW, 0644)
	if err != nil {
		return err
	}
	origin, pkg := j.graph.tasks[o.Package].Display()
	if o.Result == "fetched" {
		_, err = fmt.Fprintln(f, origin, pkg)
	} else {
		_, err = fmt.Fprintln(f, origin, pkg, detail)
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	// Category links are part of the published log layout. Recreate
	// them from durable results when resuming after a crash.
	category := o.Result
	if category == "failed" {
		category = "errors"
	}
	if category == "built" || category == "errors" || category == "fetched" || category == "ignored" && j.run.LogsForIgnored {
		if err := point(j.r, "logs/"+category+"/"+pkg+".log", "../"+pkg+".log"); err != nil {
			return err
		}
	}
	j.done[o.Package] = o
	j.counts[o.Result]++
	return nil
}

func (j *journal) prepare(c Run, m string, fresh bool) error {
	if err := j.r.MkdirAll("logs", 0755); err != nil {
		return err
	}
	publishDependencies := j.dependencies()
	jobs := make([]storage.Job, 0, len(j.graph.order))
	var queued, tobuild []string
	blocked := map[string]string{}
	for _, pkg := range j.graph.order {
		t := j.graph.tasks[pkg]
		origin, archive := t.Display()
		reason := t.RequiredBy
		if reason == "" {
			reason = "listed"
		}
		switch {
		case t.Ignore != "":
			blocked[pkg] = t.Ignore
		default:
			for _, dep := range t.Deps {
				if blocked[dep] != "" {
					_, blocked[pkg] = j.graph.tasks[dep].Display()
					break
				}
			}
		}
		if blocked[pkg] != "" {
			reason = blocked[pkg]
		}
		line := origin + " " + archive + " " + reason
		queued = append(queued, line)
		if blocked[pkg] == "" {
			tobuild = append(tobuild, line)
		}
		base, flavor, _ := strings.Cut(origin, "@")
		jobs = append(jobs, storage.Job{Options: t.Options, Distfiles: t.Distfiles, Producer: pkg, Origin: base, Flavor: flavor, Package: archive, Subpackage: t.Subpackage, Inputs: t.Inputs, Priority: j.priority[pkg], Reason: reason, ToBuild: blocked[pkg] == "", BuildDeps: t.Deps, Runtime: t.Runtime, Outputs: t.Archives()})
	}
	overlays := ""
	if len(c.Overlays) > 0 {
		overlays = " " + strings.Join(c.Overlays, " ")
	}
	saved, err := j.begin(m, fresh, overlays, jobs)
	if err != nil {
		return err
	}
	for _, dir := range []string{"errors", "built", "ignored", "fetched"} {
		if err := j.r.MkdirAll("logs/"+dir, 0755); err != nil {
			return err
		}
	}
	for _, k := range []string{"failed", "built", "ignored", "skipped", "fetched", "inspected"} {
		if err := writeAtomic(j.r, ".poudriere.ports."+k, nil); err != nil {
			return err
		}
	}

	if err = publishDependencies(); err != nil {
		return err
	}
	for _, o := range saved {
		if err = j.project(o); err != nil {
			return err
		}
	}
	for name, lines := range map[string][]string{"ports.queued": queued, "ports.tobuild": tobuild} {
		slices.Sort(lines)
		data := ""
		if len(lines) > 0 {
			data = strings.Join(lines, "\n") + "\n"
		}
		if err := writeAtomic(j.r, ".poudriere."+name, []byte(data)); err != nil {
			return err
		}
	}
	if c.Dry {
		var preview []storage.Result
		owners := map[string]string{}
		for _, job := range jobs {
			owners[job.Package] = job.Producer
		}
		for _, pkg := range j.graph.order {
			if _, ok := j.done[pkg]; ok || blocked[pkg] == "" {
				continue
			}
			kind := "skipped"
			if j.graph.tasks[pkg].Ignore != "" {
				kind = "ignored"
			}
			detail := blocked[pkg]
			if kind == "skipped" {
				detail = owners[detail]
			}
			preview = append(preview, storage.Result{Producer: pkg, Kind: kind, Detail: detail})
			if err := j.project(Outcome{Package: pkg, Result: kind, Detail: detail}); err != nil {
				return err
			}
		}
		if err = j.session.Preview(preview); err != nil {
			return err
		}
	}
	for k, v := range map[string]string{
		"started": fmt.Sprint(j.session.Started), "mastername": m, "jailname": c.Jail, "setname": c.Set, "ptname": c.Tree,
		"overlays": overlays, "stats_tobuild": strconv.Itoa(len(tobuild)), "buildname": c.Name, "stats_queued": fmt.Sprint(len(j.graph.tasks)),
	} {
		if err := j.put(k, v); err != nil {
			return err
		}
	}
	for _, k := range []string{"failed", "built", "ignored", "skipped", "fetched", "inspected"} {
		if err := j.put("stats_"+k, strconv.Itoa(j.counts[k])); err != nil {
			return err
		}
	}
	// The parallelism of a resumed build may have changed.
	entries, err := fs.ReadDir(j.r.FS(), ".")
	if err != nil {
		return err
	}
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".poudriere.status.") && !strings.HasSuffix(e.Name(), ".journal%") {
			if err := j.r.Remove(e.Name()); err != nil {
				return err
			}
		}
	}
	var ids []string
	for i := 1; i <= c.Workers; i++ {
		if err := j.idle(i); err != nil {
			return err
		}
		ids = append(ids, fmt.Sprintf("%02d", i))
	}
	if err := j.put("builders", strings.Join(ids, " ")); err != nil {
		return err
	}
	if err := j.r.Remove(".poudriere.ended"); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return err
	}
	if c.GitHash != "" {
		if err := j.put("git_hash", c.GitHash); err != nil {
			return err
		}
		if err := j.put("git_dirty", c.GitDirty); err != nil {
			return err
		}
	}
	if err := j.remaining(); err != nil {
		return err
	}
	if err := j.session.Transition("running", "parallel_build:", 0); err != nil {
		return err
	}
	return j.put("status", "parallel_build:")
}

func point(r *os.Root, link, name string) error {
	tmp := link + ".tmp%"
	_ = r.Remove(tmp)
	if err := r.Symlink(name, tmp); err != nil {
		return err
	}
	defer r.Remove(tmp)
	return r.Rename(tmp, link)
}

func (g *Graph) Execute(ctx context.Context, c Run, run Worker) (count int, err error) {
	return g.execute(ctx, c, run, "")
}

// PlanningFailed publishes the empty queue and log tree that clients
// expect even when dependency resolution failed. Leave an existing build
// untouched, including when a resume attempt fails to query the ports.
func (c Run) PlanningFailed(ctx context.Context, reason string) error {
	g, _ := Plan(nil)
	_, err := g.execute(ctx, c, nil, reason)
	return err
}

func (g *Graph) execute(ctx context.Context, c Run, run Worker, planningFailure string) (count int, err error) {
	if (run == nil && planningFailure == "") || c.Workers < 1 || c.Root == "" || !build.Valid(c.Jail) || !build.Valid(c.Tree) || c.Set != "" && !build.Valid(c.Set) || !build.Valid(c.Name) || c.Name == "latest" || c.Name == "latest-done" {
		return 0, errors.New("invalid build settings")
	}
	if c.Started.IsZero() {
		c.Started = time.Now()
	}
	parallel := c.Workers
	c.Workers = min(c.Workers, max(1, len(g.tasks)))
	m := c.Jail + "-" + c.Tree
	if c.Set != "" {
		m += "-" + c.Set
	}
	path := filepath.Join(c.Root, m)
	if err = os.MkdirAll(path, 0755); err != nil {
		return
	}
	parent, err := os.OpenRoot(path)
	if err != nil {
		return
	}
	defer parent.Close()
	if c.planning == nil {
		lock, err := lockBuild(parent, m)
		if err != nil {
			return 0, err
		}
		defer lock.Close()
	}
	err = newBuild(parent, c.Name)
	fresh := err == nil
	if planningFailure != "" && c.planning == nil && errors.Is(err, fs.ErrExist) {
		return 0, nil
	}
	if !fresh {
		if !errors.Is(err, fs.ErrExist) {
			return
		}
		st, e := parent.Lstat(c.Name)
		if e != nil || !st.IsDir() {
			return 0, fmt.Errorf("unsafe build directory %q", c.Name)
		}
	}
	r, err := parent.OpenRoot(c.Name)
	if err != nil {
		return
	}
	defer r.Close()
	db, err := storage.Open(c.Root, m, true)
	if err != nil {
		return 0, err
	}
	defer db.Close()
	if err = build.ReconcileCleanup(db, parent); err != nil {
		return 0, err
	}
	j := journal{db: db, r: r, graph: g, done: map[string]Outcome{}, counts: map[string]int{}, run: c, active: map[string]bool{}}
	if err = j.prepare(c, m, fresh); err != nil {
		if j.session != nil {
			err = errors.Join(err, j.session.Finish("crashed", "stopped:crashed:", err.Error(), time.Now().Unix()))
		}
		return
	}
	defer func() {
		for id := 1; id <= c.Workers; id++ {
			err = errors.Join(err, j.idle(id))
		}
		if !c.Dry || !c.DisableJSON {
			err = errors.Join(err, j.sample(parallel))
		}
		err = errors.Join(err, sealLogs(db, r, j.session.Token))
		state, status, reason := "completed", "stopped:done:", ""
		switch {
		case ctx.Err() != nil:
			state, status, reason = "interrupted", "stopped:sigterm:", context.Cause(ctx).Error()
		case planningFailure != "":
			state, status, reason = "planning_failed", "stopped:crashed:err:"+planningFailure, planningFailure
		case err != nil:
			state, status, reason = "crashed", "stopped:crashed:", err.Error()
		case c.Dry:
			state = "dry_run"
		}
		ended := time.Now().Unix()
		exportErr := errors.Join(j.session.Finish(state, status, reason, ended), j.put("ended", fmt.Sprint(ended)), j.put("status", status))
		if len(j.active) != 0 {
			clear(j.active)
			exportErr = errors.Join(exportErr, j.remaining())
		}
		if err == nil && exportErr == nil && !c.Dry && !c.NoCommit && planningFailure == "" && ctx.Err() == nil {
			exportErr = point(parent, "latest-done", c.Name)
		}
		exportErr = errors.Join(exportErr, c.reports(path, db))
		if exportErr == nil && c.DisableJSON {
			exportErr = build.RecordHistory(db, parent)
		}
		if exportErr == nil {
			exportErr = db.Exported(j.session.Token)
		}
		err = errors.Join(err, exportErr)
		if c.Dry || planningFailure != "" {
			return
		}
		if err != nil {
			err = errors.Join(err, c.Hook.Call("bulk", 0, "crashed"))
		} else {
			args := []string{"done"}
			for _, k := range []string{"built", "failed", "ignored", "skipped", "fetched"} {
				args = append(args, strconv.Itoa(j.counts[k]))
			}
			err = c.Hook.Call("bulk", 0, args...)
		}
	}()
	if c.DisableJSON && (fresh || c.planning != nil) {
		for _, name := range []string{".data.json", ".data.mini.json"} {
			if err = writeAtomic(r, name, nil); err != nil {
				return
			}
		}
	}
	if c.NoCommit || c.Dry {
		if err = writeAtomic(r, build.NoCommitMarker, nil); err != nil {
			return
		}
	} else if e := r.Remove(build.NoCommitMarker); e != nil && !os.IsNotExist(e) {
		return 0, e
	}
	if err = point(parent, "latest", c.Name); err != nil {
		return
	}
	if planningFailure != "" {
		return 0, nil
	}
	if c.Dry {
		return 0, nil
	}
	if err = j.sample(parallel); err != nil {
		return
	}
	if err = c.reports(path, db); err != nil {
		return
	}
	if c.JSONInterval > 0 || c.DisableJSON {
		stop := j.updates(path, parallel)
		defer stop()
	}
	if err = c.Hook.Call("bulk", 0, "start"); err != nil {
		return
	}
	err = g.schedule(ctx, c.Workers, run, &j, c.Testport)
	if c.CloseBuilders != nil {
		err = errors.Join(err, c.CloseBuilders())
	}
	if err != nil {
		return
	}
	count = j.counts["failed"] + j.counts["skipped"]
	if c.Testport && count > 0 {
		c.NoCommit = true
		if err = writeAtomic(r, build.NoCommitMarker, nil); err != nil {
			return
		}
		// The journal includes the test target even though the dependency
		// scheduler does not. Close its queue entry with the blocking job.
		for _, pkg := range g.order {
			target := g.tasks[pkg]
			if _, done := j.done[pkg]; done || !target.Test {
				continue
			}
			for _, dep := range target.Deps {
				if o := j.done[dep]; o.Result == "failed" || o.Result == "skipped" {
					if err = j.commit(Outcome{Package: pkg, Result: "skipped", Detail: dep}, 0); err != nil {
						return
					}
					break
				}
			}
		}
		return
	}
	if c.Finalize != nil && !(c.SkipCommitOnFailure && j.counts["failed"] > 0) {
		// A dependency receipt is not evidence that the target finished.
		// Recovery must leave the target interrupted if the process dies here.
		state := "publishing"
		if c.Testport {
			state = "publishing_dependencies"
		}
		if err = j.session.Transition(state, "committing:", 0); err != nil {
			return
		}
		if err = j.put("status", "committing:"); err != nil {
			return
		}
		built := make(map[string]bool, len(j.done))
		for pkg, o := range j.done {
			built[pkg] = o.available() || o.lostCompletion()
		}
		if err = c.Finalize(ctx, built); err != nil {
			return
		}
	}
	if c.Testport {
		if err = j.session.Transition("running", "testing:", 0); err != nil {
			return
		}
		if err = j.put("status", "testing:"); err != nil {
			return
		}
		// All builders are drained. The target gets a private jail with
		// the committed dependencies and does not publish its own archive.
		j.run.StartBuilders = nil
		err = g.schedule(ctx, 1, run, &j, false)
		count = j.counts["failed"] + j.counts["skipped"]
	}
	return
}

// Serialize the top index across different masters. Per-master updates
// already hold the ordinary build lock.
func (c Run) reports(path string, db *storage.DB) error {
	if !c.DisableJSON {
		if err := build.Publish("build", filepath.Join(path, c.Name)); err != nil {
			return err
		}
	}
	if c.Report != nil {
		if err := c.publishReport(filepath.Join(path, c.Name)); err != nil {
			return err
		}
	}
	if c.DisableJSON {
		return nil
	}
	if err := build.PublishMaster(path, db); err != nil {
		return err
	}
	root, err := os.Open(c.Root)
	if err != nil {
		return err
	}
	defer root.Close()
	if err = syscall.Flock(int(root.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}
	return build.Publish("top", c.Root)
}

// Recover closes an interrupted journal after its worker resources have
// been reclaimed. Never infer ownership from the latest link alone. The
// native lock and manifest must agree, and a live coordinator wins.
func (c Run) Recover(master string) error {
	if !build.Valid(master) {
		return errors.New("invalid master")
	}
	path := filepath.Join(c.Root, master)
	parent, err := os.OpenRoot(path)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer parent.Close()
	lock, err := parent.OpenFile(".build.lock", os.O_RDWR|syscall.O_NOFOLLOW, 0)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return fmt.Errorf("lock %s: %w", master, err)
	}
	latest, _ := parent.Readlink("latest")
	// A kill before latest is switched can leave an active transaction
	// associated with a different directory, including a resumed build.
	if _, e := os.Lstat(filepath.Join(storage.Directory(c.Root), master, "poudriere.db")); e == nil {
		db, e := storage.Open(c.Root, master, true)
		if e != nil {
			return e
		}
		defer db.Close()
		if e = build.ReconcileCleanup(db, parent); e != nil {
			return e
		}
		rows, e := db.Query("SELECT name FROM builds WHERE deleting=0 AND (export_pending=1 OR ended_at IS NULL) ORDER BY id")
		if e != nil {
			return e
		}
		defer rows.Close()
		var active []string
		for rows.Next() {
			var name string
			if e = rows.Scan(&name); e != nil {
				return e
			}
			active = append(active, name)
		}
		if e = rows.Err(); e != nil {
			return e
		}
		for _, name := range active {
			if e = c.recoverBuild(parent, master, name, true); e != nil {
				return e
			}
			if name == latest {
				latest = ""
			}
		}
	} else if !os.IsNotExist(e) {
		return e
	}
	return c.recoverBuild(parent, master, latest, false)
}

func (c Run) recoverBuild(parent *os.Root, master, name string, active bool) error {
	if !build.Valid(name) || name == "latest" || name == "latest-done" {
		return nil
	}
	st, err := parent.Lstat(name)
	if err != nil || !st.IsDir() {
		return nil
	}
	r, err := parent.OpenRoot(name)
	if err != nil {
		return err
	}
	defer r.Close()
	status, err := r.ReadFile(".poudriere.status")
	if !active && (err != nil || strings.HasPrefix(string(status), "stopped:")) {
		return nil
	}
	final, ended := "stopped:crashed:", time.Now().Unix()
	var projection *storage.DB
	var dry bool
	token, e := r.ReadFile(storage.Marker)
	if active && os.IsNotExist(e) {
		if pending, pe := r.ReadFile(pendingMarker); pe == nil {
			token, e = pending, nil
		}
	}
	if e == nil {
		db, e := storage.Open(c.Root, master, true)
		if e != nil {
			return e
		}
		defer db.Close()
		key := strings.TrimSpace(string(token))
		var state string
		projection = db
		if e = db.QueryRow("SELECT state,dry FROM builds WHERE name=? AND token=?", name, key).Scan(&state, &dry); e != nil {
			return e
		}
		if err = sealLogs(db, r, key); err != nil {
			return err
		}
		if _, pe := r.Lstat(storage.Marker); os.IsNotExist(pe) {
			if err = r.Rename(pendingMarker, storage.Marker); err != nil {
				return err
			}
		}
		published := false
		if state == "publishing" && c.RecoverPublication != nil {
			published, e = c.RecoverPublication(name, key)
			if e != nil {
				return e
			}
		}
		final, ended, e = db.Recover(name, key, published)
		if e != nil {
			return e
		}
		if err = repairProjection(db, r, master, name, key); err != nil {
			return err
		}
	} else if os.IsNotExist(e) {
		data, err := r.ReadFile(".plan.json")
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		var m manifest
		if json.Unmarshal(data, &m) != nil || m.Name != name || m.Master != master {
			return errors.New("invalid interrupted build manifest")
		}
	} else {
		return e
	}
	j := journal{r: r}
	entries, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		return err
	}
	for _, e := range entries {
		id, ok := strings.CutPrefix(e.Name(), ".poudriere.status.")
		if !ok {
			continue
		}
		if n, err := strconv.Atoi(id); err == nil && n > 0 && n <= 999 {
			if err := j.idle(n); err != nil {
				return err
			}
		}
	}
	if err = j.put("ended", fmt.Sprint(ended)); err != nil {
		return err
	}
	if err = j.put("status", final); err != nil {
		return err
	}
	if final == "stopped:done:" && !dry && build.CommitEnabled(parent, name) {
		if err = point(parent, "latest-done", name); err != nil {
			return err
		}
	}
	c.Name = name
	if err = c.reports(parent.Name(), projection); err != nil {
		return err
	}
	if projection != nil {
		if c.DisableJSON {
			if err = build.RecordHistory(projection, parent); err != nil {
				return err
			}
		}
		return projection.Exported(strings.TrimSpace(string(token)))
	}
	return nil
}

func (c Run) publishReport(dir string) error {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer r.Close()
	const next = "build.html.tmp%"
	_ = r.Remove(next)
	file, err := r.OpenFile(next, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if err != nil {
		return err
	}
	defer r.Remove(next)
	if err = errors.Join(c.Report(file), file.Close()); err != nil {
		return err
	}
	if err = r.Rename(next, "build.html"); err != nil {
		return err
	}
	return point(r, "index.html", "build.html")
}

// This full inventory is opt-in because rewriting it for every transition
// is expensive for a complete ports tree.
func (j *journal) remaining() error {
	if !j.run.TrackRemaining {
		return nil
	}
	var buf strings.Builder
	for _, pkg := range j.graph.order {
		if _, done := j.done[pkg]; done || j.active[pkg] {
			continue
		}
		task := j.graph.tasks[pkg]
		status := "ready-to-run"
		for _, dep := range task.Deps {
			if _, done := j.done[dep]; !done {
				status = "waiting-on-dependency"
				break
			}
		}
		_, name := task.Display()
		fmt.Fprintln(&buf, name, status)
	}
	return writeAtomic(j.r, ".poudriere.ports.remaining", []byte(buf.String()))
}
