// Package engine schedules a validated package graph. Only the coordinator
// mutates queue state. Workers own their individual log streams.
package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"strings"
	"time"

	"poudriere/internal/build"
)

type Task struct {
	OptionalFlavor bool              `json:"optional_flavor,omitempty"`
	DefaultFlavor  string            `json:"default_flavor,omitempty"`
	ExpectedNames  map[string]string `json:"-"`
	RuntimeOrigins map[string]string `json:"runtime_origins,omitempty"`
	Subpackage     string            `json:"subpackage,omitempty"`
	RequiredBy     string            `json:"required_by,omitempty"`
	Prefix         string            `json:"prefix,omitempty"`
	Options        []string          `json:"options,omitempty"`
	Runtime        []string          `json:"run_dependencies,omitempty"`

	Subpackages map[string]string `json:"subpackages,omitempty"`
	NeedRoot    bool              `json:"need_root,omitempty"`
	Restricted  bool              `json:"restricted,omitempty"`

	Distfiles []string `json:"distfiles,omitempty"`
	Inputs    string   `json:"inputs,omitempty"`
	Origin    string   `json:"origin"`
	Package   string   `json:"package"`
	Deps      []string `json:"dependencies,omitempty"`
	Ignore    string   `json:"ignore,omitempty"`
	Test      bool     `json:"test,omitempty"`
}

// Display identifies the requested output. A job still uses its primary
// package as the internal key when a subpackage pulled it into the graph.
func (t Task) Display() (string, string) {
	origin := t.Origin
	if t.DefaultFlavor != "" && !strings.Contains(origin, "@") {
		origin += "@" + t.DefaultFlavor
	}
	if t.Subpackage != "" {
		pkg := t.Subpackages[t.Subpackage]
		if pkg == "" {
			pkg = t.Package
		}
		return origin + "~" + t.Subpackage, pkg
	}
	return origin, t.Package
}

// The reference records the bare default origin as the reason a
// dependency was queued, even when its own row shows the flavor.
func (t Task) Requester() string {
	origin, _ := t.Display()
	base, sub, hasSub := strings.Cut(origin, "~")
	base = strings.TrimSuffix(base, "@"+t.DefaultFlavor)
	if hasSub {
		return base + "~" + sub
	}
	return base
}

// Archives returns the primary package followed by the other files produced
// assigned to this job. Separately requested outputs have their own tasks.
func (t Task) Archives() []string {
	names := []string{t.Package}
	for _, pkg := range t.Subpackages {
		names = append(names, pkg)
	}
	slices.Sort(names[1:])
	return names
}

type Graph struct {
	tasks      map[string]Task
	dependents map[string][]string
	order      []string
}

// Plan validates missing dependencies and cycles before any work starts.
func Plan(tasks []Task) (*Graph, error) {
	g := &Graph{tasks: make(map[string]Task), dependents: make(map[string][]string)}
	need := map[string]int{}
	outputs := map[string]string{}
	for _, task := range tasks {
		if !build.Valid(task.Package) || strings.ContainsAny(task.Package, " \t:") || task.Origin == "" || strings.ContainsAny(task.Origin, "\r\n\t :") {
			return nil, fmt.Errorf("invalid package %q or origin %q", task.Package, task.Origin)
		}
		for _, name := range task.Archives() {
			if !build.Valid(name) || strings.ContainsAny(name, " \t:") {
				return nil, fmt.Errorf("invalid package %q", name)
			}
			if owner, ok := outputs[name]; ok {
				return nil, fmt.Errorf("duplicate package %s from %s and %s", name, owner, task.Origin)
			}
			outputs[name] = task.Origin
		}
		task.ExpectedNames = maps.Clone(task.ExpectedNames)
		task.RuntimeOrigins = maps.Clone(task.RuntimeOrigins)
		task.Subpackages = maps.Clone(task.Subpackages)
		task.Options = slices.Clone(task.Options)
		task.Runtime = slices.Clone(task.Runtime)
		task.Distfiles = slices.Clone(task.Distfiles)
		task.Deps = slices.Clone(task.Deps)
		slices.Sort(task.Deps)
		task.Deps = slices.Compact(task.Deps)
		g.tasks[task.Package] = task
	}
	for _, task := range tasks {
		for _, dep := range g.tasks[task.Package].Deps {
			if _, ok := g.tasks[dep]; !ok {
				return nil, fmt.Errorf("%s requires missing package %s", task.Package, dep)
			}
			g.dependents[dep] = append(g.dependents[dep], task.Package)
			need[task.Package]++
		}
		if need[task.Package] == 0 {
			g.order = append(g.order, task.Package)
		}
	}
	for i := 0; i < len(g.order); i++ {
		for _, child := range g.dependents[g.order[i]] {
			need[child]--
			if need[child] == 0 {
				g.order = append(g.order, child)
			}
		}
	}
	if len(g.order) != len(tasks) {
		return nil, errors.New("dependency cycle in package graph")
	}
	// When all flavors were requested, an ignored dependency of a listed
	// secondary flavor must not make bulk fail. Keep the original cause
	// through intermediate jobs. A build failure still causes a skip.
	ignored := map[string]string{}
	for _, pkg := range g.order {
		task := g.tasks[pkg]
		if task.Ignore != "" {
			ignored[pkg] = pkg
			continue
		}
		for _, dep := range task.Deps {
			if cause := ignored[dep]; cause != "" {
				ignored[pkg] = cause
				if task.OptionalFlavor {
					spec, archive := g.tasks[cause].Display()
					task.Ignore = fmt.Sprintf("Dependent port %s | %s ignored", spec, archive)
					g.tasks[pkg] = task
				}
				break
			}
		}
	}
	return g, nil
}

// ErrBuilder indicates an infrastructure failure. It aborts the run and
// leaves unfinished packages eligible for a later resume.
var ErrBuilder = errors.New("builder unavailable")

type PhaseFailure struct {
	// PackageReady is set only after a nonfatal QA failure when the
	// declared outputs were still collected for downstream builds.
	PackageReady bool
	Phase        string
	Err          error
}

func (e *PhaseFailure) Error() string { return e.Phase + ": " + e.Err.Error() }
func (e *PhaseFailure) Unwrap() error { return e.Err }

type Worker func(context.Context, int, Task, io.Writer) error

type Outcome struct {
	FailureReason string `json:"-"`
	PackageReady  bool   `json:"package_ready,omitempty"`
	Package       string `json:"package"`
	Result        string `json:"result"`
	Detail        string `json:"detail,omitempty"`
	Elapsed       int    `json:"elapsed"`
}

// ErrFetched lets the worker report a verified remote archive through
// the same completion channel as a source build.
var ErrFetched = errors.New("package fetched")

// ErrInspected means that the previous archive still links against its dependencies.
var ErrInspected = errors.New("package inspected")

func (o Outcome) LostCompletion() bool {
	return record(o).LostCompletion()
}

func (o Outcome) available() bool {
	return o.PackageReady && o.Result == "failed" || o.Result == "built" || o.Result == "fetched" || o.Result == "inspected"
}

type completion struct {
	worker  int
	outcome Outcome
	err     error
}

// schedule never writes an outcome for a cancelled package. On the next
// invocation it is queued again, while durable terminal outcomes are reused.
func (g *Graph) schedule(ctx context.Context, n int, run Worker, j *journal, dependenciesOnly bool) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	left := map[string]int{}
	failed := map[string]string{}
	ready := readyQueue{priority: j.priority}
	for _, pkg := range g.order {
		if dependenciesOnly && g.tasks[pkg].Test {
			continue
		}
		if _, ok := j.done[pkg]; ok {
			continue
		}
		for _, dep := range g.tasks[pkg].Deps {
			if result, ok := j.done[dep]; ok {
				if !result.available() {
					failed[pkg] = dep
				}
			} else {
				left[pkg]++
			}
		}
		if left[pkg] == 0 {
			ready.push(pkg, j.run)
		}
	}
	if ready.count == 0 {
		return nil
	}
	if err := j.run.Hook.Call("start_builders", 0, "start"); err != nil {
		return err
	}
	// Freeze the reference once, before the first build_queue hook. If
	// testport reuses every dependency, only the target reaches this point.
	if snapshot := j.run.Builders.Snapshot; snapshot != nil {
		if err := snapshot(ctx); err != nil {
			return err
		}
		j.run.Builders.Snapshot = nil
	}
	n = min(n, len(g.tasks)-len(j.done))
	if j.run.Builders.Start != nil {
		if err := j.run.Builders.Start(ctx, n); err != nil {
			return err
		}
	}
	idle := make([]int, n)
	for i := range idle {
		idle[i] = n - i
	}
	results := make(chan completion, n)
	if err := j.run.Hook.Call("start_builders", 0, "stop"); err != nil {
		return err
	}
	if err := j.run.Hook.Call("build_queue", 0, "start"); err != nil {
		return err
	}
	var active int
	defer func() {
		cancel()
		for ; active > 0; active-- {
			<-results
		}
	}()
	finish := func(o Outcome, id int) error {
		ready.release(o.Package)
		if err := j.commit(o, id); err != nil {
			return err
		}
		for _, child := range g.dependents[o.Package] {
			if dependenciesOnly && g.tasks[child].Test {
				continue
			}
			if _, ok := j.done[child]; ok {
				continue
			}
			if !o.available() {
				failed[child] = o.Package
			}
			left[child]--
			if left[child] == 0 {
				ready.push(child, j.run)
			}
		}
		return nil
	}
	for ready.count > 0 || active > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		var pkg string
		if len(idle) > 0 {
			pkg = ready.pop()
		}
		if pkg != "" {
			task := g.tasks[pkg]
			if task.Ignore != "" || failed[pkg] != "" {
				o := Outcome{Package: pkg, Result: "skipped", Detail: failed[pkg]}
				if task.Ignore != "" {
					o.Result, o.Detail = "ignored", task.Ignore
				}
				if err := finish(o, 0); err != nil {
					return err
				}
				continue
			}
			id := idle[len(idle)-1]
			idle = idle[:len(idle)-1]
			started := buildClock()
			if err := j.start(id, task, started); err != nil {
				return err
			}
			active++
			go func() {
				c := completion{worker: id, outcome: Outcome{Package: pkg, Result: "built"}}
				start := time.Now()
				defer func() {
					if e := recover(); e != nil {
						c.err = fmt.Errorf("builder %d panicked: %v", id, e)
					}
					c.outcome.Elapsed = int(time.Since(start).Seconds())
					results <- c
				}()
				if c.err = delay(ctx, j.run.RunnerEnterDelay); c.err != nil {
					return
				}
				log, err := j.log(pkg)
				if err != nil {
					c.err = err
					return
				}
				defer log.Close()
				attemptStart := j.offset(pkg)
				var dst io.Writer = log
				if j.run.TimestampLogs {
					dst = &timestampLog{dst: log, start: start}
				}
				jobCtx := j.jobContext(ctx, id, task, started)
				if err := run(jobCtx, id, task, dst); errors.Is(err, ErrFetched) {
					c.outcome.Result = "fetched"
				} else if errors.Is(err, ErrInspected) {
					c.outcome.Result = "inspected"
					c.outcome.Detail = "no rebuild needed for shlib chase"
				} else if err != nil {
					fmt.Fprintln(dst, "\n", err)
					if errors.Is(err, ErrBuilder) {
						c.err = err
						return
					}
					c.outcome.Result = "failed"
					cause := err
					phase, reason := "build", ""
					var failure *PhaseFailure
					if errors.As(err, &failure) {
						phase = failure.Phase
						cause = failure.Err
						c.outcome.PackageReady = failure.PackageReady
					}
					// Keep the diagnostic separate from the legacy error class.
					msg := strings.TrimSpace(cause.Error())
					if len(msg) > 1024 {
						msg = strings.ToValidUTF8(msg[:1024], "")
					}
					c.outcome.FailureReason = msg
					if j.run.ClassifyFailure {
						_, displayName := task.Display()
						if src, e := j.r.Open("logs/" + displayName + ".log"); e == nil {
							reason = failureReason(io.NewSectionReader(src, attemptStart, j.offset(pkg)-attemptStart))
							src.Close()
						}
					}
					c.outcome.Detail = phase + " " + reason
				}
				c.err = errors.Join(logTrailer(dst, task, c.outcome.Result, time.Since(start)), log.Sync(), delay(ctx, j.run.RunnerExitDelay))
			}()
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case c := <-results:
			active--
			if err := delay(ctx, j.run.QueueReadDelay); err != nil {
				return err
			}
			if err := ctx.Err(); err != nil {
				return err
			}
			if c.err != nil {
				return c.err
			}
			if err := finish(c.outcome, c.worker); err != nil {
				return err
			}
			if err := j.idle(c.worker); err != nil {
				return err
			}
			idle = append(idle, c.worker)
		}
	}
	return j.run.Hook.Call("build_queue", 0, "stop")
}

// Len returns the job count without copying the dry-run order.
func (g *Graph) Len() int { return len(g.order) }

// Packages returns a dependency-first dry-run order.
func (g *Graph) Packages() []string { return slices.Clone(g.order) }

// Tasks returns a dependency-first snapshot. Mutating it cannot alter a run.
func (g *Graph) Tasks() []Task {
	tasks := make([]Task, 0, len(g.order))
	for _, pkg := range g.order {
		t := g.tasks[pkg]
		t.ExpectedNames = maps.Clone(t.ExpectedNames)
		t.RuntimeOrigins = maps.Clone(t.RuntimeOrigins)
		t.Subpackages = maps.Clone(t.Subpackages)
		t.Options = slices.Clone(t.Options)
		t.Runtime = slices.Clone(t.Runtime)
		t.Distfiles = slices.Clone(t.Distfiles)
		t.Deps = slices.Clone(t.Deps)
		tasks = append(tasks, t)
	}
	return tasks
}

func SameTask(a, b Task) bool {
	return a.NeedRoot == b.NeedRoot && slices.Equal(a.Runtime, b.Runtime) && maps.Equal(a.RuntimeOrigins, b.RuntimeOrigins) && a.Prefix == b.Prefix && a.Restricted == b.Restricted && maps.Equal(a.Subpackages, b.Subpackages) && a.Package == b.Package && a.Origin == b.Origin && a.Ignore == b.Ignore && a.Test == b.Test && a.Inputs == b.Inputs && slices.Equal(a.Deps, b.Deps) && slices.Equal(a.Distfiles, b.Distfiles)
}

// Pending filters a graph without dropping edges between pending tasks.
// A cached package is usable only if all its dependencies are also current.
func (g *Graph) Pending(current func(Task) bool) (*Graph, error) {
	return g.Incremental(current, false)
}
func (g *Graph) Incremental(current func(Task) bool, skipRecursive bool) (*Graph, error) {
	reused := make(map[string]bool)
	for _, t := range g.Tasks() {
		if (skipRecursive || g.CanReuse(t, reused)) && current(t) {
			reused[t.Package] = true
		}
	}
	return g.AfterReuse(reused)
}

// CanReuse checks already verified producers in dependency order. Missing
// build tools don't invalidate consumers with complete ports metadata.
func (g *Graph) CanReuse(t Task, reused map[string]bool) bool {
	for _, dep := range t.Deps {
		producer := g.tasks[dep]
		if !reused[dep] && (t.genericDep(producer) || t.RequiresRuntime(producer)) {
			return false
		}
	}
	return true
}

func (t Task) genericDep(producer Task) bool {
	return t.Prefix == "" && producer.Origin != "ports-mgmt/pkg" && producer.Origin != "ports-mgmt/pkg-devel"
}

// AfterReuse keeps consumers waiting on pending runtime dependencies of
// cached intermediates, including when -S allows their reuse.
func (g *Graph) AfterReuse(reused map[string]bool) (*Graph, error) {
	cached := map[string][]string{}
	var tasks []Task
	for _, key := range g.order {
		t := g.tasks[key]
		var deps []string
		for _, dep := range t.Deps {
			producer := g.tasks[dep]
			if reused[key] && !t.RequiresRuntime(producer) && !(t.genericDep(producer) && t.Runtime == nil) {
				continue
			}
			if pending, hit := cached[dep]; hit {
				deps = append(deps, pending...)
			} else {
				deps = append(deps, dep)
			}
		}
		if reused[key] {
			slices.Sort(deps)
			cached[key] = slices.Compact(deps)
			continue
		}
		t.Deps = deps
		tasks = append(tasks, t)
	}
	return Plan(tasks)
}

// Trim drops build-only requirements that are unreachable once a listed
// port is cached. Runtime dependencies and the pkg bootstrap stay in the
// queue. Follow the original graph through cached intermediate nodes.
func (g *Graph) Trim(full *Graph) (*Graph, error) {
	needed := map[string]bool{}
	producers := map[string]string{}
	for pkg, t := range full.tasks {
		if t.RequiredBy == "" || t.RequiredBy == "listed" || t.Origin == "ports-mgmt/pkg" || t.Origin == "ports-mgmt/pkg-devel" {
			needed[pkg] = true
		}
		for _, name := range t.Archives() {
			producers[name] = pkg
		}
	}
	for _, pkg := range slices.Backward(full.order) {
		if !needed[pkg] {
			continue
		}
		t := full.tasks[pkg]
		if _, building := g.tasks[pkg]; building {
			for _, dep := range t.Deps {
				needed[dep] = true
			}
		} else {
			for _, dep := range t.Runtime {
				needed[producers[dep]] = true
			}
		}
	}
	var tasks []Task
	for _, pkg := range g.order {
		if needed[pkg] {
			tasks = append(tasks, g.tasks[pkg])
		}
	}
	if len(tasks) == len(g.tasks) {
		return g, nil
	}
	return Plan(tasks)
}

// Log parsers use these lines to distinguish completed jobs from crashes.
func logTrailer(dst io.Writer, task Task, result string, elapsed time.Duration) error {
	spec, archive := task.Display()
	_, err := fmt.Fprintf(dst, "build of %s | %s ended at %s\nbuild time: %s\n", spec, archive, time.Now().Format("2006-01-02T15:04:05-07:00"), build.Duration(int(elapsed.Seconds())))
	if err == nil && result == "failed" {
		_, err = fmt.Fprintln(dst, "!!! build failure encountered !!!")
	}
	return err
}

// RequiresRuntime accounts for a subpackage whose archive name differs
// from the producer used as a scheduler key.
func (t Task) RequiresRuntime(producer Task) bool {
	for _, name := range producer.Archives() {
		if slices.Contains(t.Runtime, name) {
			return true
		}
	}
	return false
}

func delay(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-time.After(d):
		return nil
	}
}
