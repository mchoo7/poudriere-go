package engine

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"poudriere/internal/build"
)

type Run struct {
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
	SkipCommitOnFailure bool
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
	priority map[string]int
	active   map[string]bool
	r        *os.Root
	graph    *Graph
	done     map[string]Outcome
	counts   map[string]int
	run      Run
}

func writeAtomic(r *os.Root, path string, data []byte) error {
	tmp := path + ".tmp%"
	_ = r.Remove(tmp)
	f, err := r.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	defer r.Remove(tmp)
	_, err = f.Write(data)
	if err == nil {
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
	return writeAtomic(j.r, path, []byte(value+"\n"))
}

func (j *journal) start(id int, t Task, now int64) error {
	j.active[t.Package] = true
	if err := j.remaining(); err != nil {
		return err
	}
	origin, pkg := t.Display()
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

// Persist an immutable result first. Projection files can be rebuilt from
// these records if the process dies between writes.
func (j *journal) commit(o Outcome, id int) error {
	delete(j.active, o.Package)
	data, err := json.Marshal(o)
	if err != nil {
		return err
	}
	if err := writeAtomic(j.r, ".results/"+o.Package, data); err != nil {
		return err
	}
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
	plan := manifest{Master: m, Name: c.Name, Tasks: j.graph.tasks, Started: c.Started.Unix()}
	switch data, err := j.r.ReadFile(".plan.json"); {
	case err == nil:
		var saved manifest
		if json.Unmarshal(data, &saved) != nil || saved.Name != c.Name || saved.Master != m {
			return errors.New("invalid saved build plan")
		}
		// Compare persisted fields only. Metadata lookup caches are not
		// exported and empty slices round trip through JSON as nil.
		have, _ := json.Marshal(saved.Tasks)
		want, _ := json.Marshal(plan.Tasks)
		if !bytes.Equal(have, want) {
			return errors.New("saved build plan differs, use another -B name")
		}
		plan = saved
	case !errors.Is(err, fs.ErrNotExist):
		return err
	default:
		if !fresh {
			old, err := readLegacy(j.r, c, m, j.graph)
			if err != nil {
				return err
			}
			if c.Original != nil && !reflect.DeepEqual(c.Original, old) {
				return errors.New("original build changed during repository preparation")
			}
			plan.Started, plan.Imported = old.Started, old.Results
		}
		for _, dir := range []string{"logs", ".results"} {
			if err := j.r.Mkdir(dir, 0755); err != nil {
				st, e := j.r.Lstat(dir)
				if fresh || !os.IsExist(err) || e != nil || !st.IsDir() {
					return err
				}
			}
		}
		// Persist imported results atomically with the plan, before any
		// legacy append-only files can be truncated or reconstructed.
		data, err := json.Marshal(plan)
		if err != nil {
			return err
		}
		if err := writeAtomic(j.r, ".plan.json", data); err != nil {
			return err
		}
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
	if err := j.dependencies(); err != nil {
		return err
	}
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
		if o, ok := plan.Imported[pkg]; ok {
			if o.Package != pkg {
				return fmt.Errorf("invalid imported outcome for %s", pkg)
			}
			if err := j.project(o); err != nil {
				return err
			}
			continue
		}
		data, err := j.r.ReadFile(".results/" + pkg)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return err
		}
		var o Outcome
		if json.Unmarshal(data, &o) != nil || o.Package != pkg {
			return fmt.Errorf("invalid saved outcome for %s", pkg)
		}
		if err := j.project(o); err != nil {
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
		for _, pkg := range j.graph.order {
			if _, ok := j.done[pkg]; ok || blocked[pkg] == "" {
				continue
			}
			kind := "skipped"
			if j.graph.tasks[pkg].Ignore != "" {
				kind = "ignored"
			}
			if err := j.project(Outcome{Package: pkg, Result: kind, Detail: blocked[pkg]}); err != nil {
				return err
			}
		}
	}
	overlays := ""
	if len(c.Overlays) != 0 {
		overlays = " " + strings.Join(c.Overlays, " ")
	}
	for k, v := range map[string]string{
		"started": fmt.Sprint(plan.Started), "mastername": m, "jailname": c.Jail, "setname": c.Set, "ptname": c.Tree,
		"overlays": overlays, "stats_tobuild": strconv.Itoa(len(tobuild)), "buildname": c.Name, "stats_queued": fmt.Sprint(len(plan.Tasks)),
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
	lock, err := parent.OpenFile(".build.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return 0, fmt.Errorf("lock %s: %w", m, err)
	}
	err = parent.Mkdir(c.Name, 0755)
	fresh := err == nil
	if planningFailure != "" && errors.Is(err, fs.ErrExist) {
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
	j := journal{r: r, graph: g, done: map[string]Outcome{}, counts: map[string]int{}, run: c, active: map[string]bool{}}
	if err = j.prepare(c, m, fresh); err != nil {
		return
	}
	if c.DisableJSON && fresh {
		for _, name := range []string{".data.json", ".data.mini.json"} {
			if err = writeAtomic(r, name, nil); err != nil {
				return
			}
		}
	}
	defer func() {
		status := "stopped:done:"
		if err != nil {
			status = "stopped:crashed:"
		}
		if planningFailure != "" {
			status = "stopped:crashed:err:" + planningFailure
		}
		if ctx.Err() != nil {
			status = "stopped:sigterm:"
		}
		for id := 1; id <= c.Workers; id++ {
			err = errors.Join(err, j.idle(id))
		}
		if !c.DisableJSON {
			err = errors.Join(err, j.sample(parallel))
		}
		err = errors.Join(err, j.put("ended", fmt.Sprint(time.Now().Unix())), j.put("status", status))
		if err == nil && !c.Dry && planningFailure == "" {
			err = point(parent, "latest-done", c.Name)
		}
		err = errors.Join(err, c.reports(path))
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
	if err = point(parent, "latest", c.Name); err != nil {
		return
	}
	if planningFailure != "" {
		// There is no validated plan yet. A subsequent real build can
		// import the empty result files through the legacy resume path.
		return 0, r.Remove(".plan.json")
	}
	if c.Dry {
		return 0, nil
	}
	if !c.DisableJSON {
		if err = j.sample(parallel); err != nil {
			return
		}
	}
	if err = c.reports(path); err != nil {
		return
	}
	if c.JSONInterval > 0 && !c.DisableJSON {
		stop := j.updates(path, parallel)
		defer stop()
	}
	if err = c.Hook.Call("bulk", 0, "start"); err != nil {
		return
	}
	err = g.schedule(ctx, c.Workers, run, &j)
	if c.CloseBuilders != nil {
		err = errors.Join(err, c.CloseBuilders())
	}
	if err != nil {
		return
	}
	count = j.counts["failed"] + j.counts["skipped"]
	if c.Finalize != nil && !(c.SkipCommitOnFailure && j.counts["failed"] > 0) {
		if err = j.put("status", "committing:"); err != nil {
			return
		}
		built := make(map[string]bool, len(j.done))
		for pkg, o := range j.done {
			built[pkg] = o.available() || o.lostCompletion()
		}
		err = c.Finalize(ctx, built)
	}
	return
}

// Serialize the top index across different masters. Per-master updates
// already hold the ordinary build lock.
func (c Run) reports(path string) error {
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
	if err := build.Publish("jail", path); err != nil {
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
	name, err := parent.Readlink("latest")
	if err != nil || !build.Valid(name) {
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
	if err != nil || strings.HasPrefix(string(status), "stopped:") {
		return nil
	}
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
	if err = j.put("ended", fmt.Sprint(time.Now().Unix())); err != nil {
		return err
	}
	if err = j.put("status", "stopped:crashed:"); err != nil {
		return err
	}
	c.Name = name
	return c.reports(path)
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
