package engine

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"poudriere/internal/build"
)

func task(name string, deps ...string) Task {
	return Task{Package: name, Origin: "devel/" + name, Deps: deps}
}

func runConfig(t *testing.T) Run {
	return Run{Root: t.TempDir(), Workers: 2, Jail: "15amd64", Tree: "default", Name: "test"}
}

func TestValidate(t *testing.T) {
	for _, tasks := range [][]Task{
		{task("a", "b"), task("b", "a")}, {task("missing", "other")}, {task("a"), task("a")}, {task("../bad")},
	} {
		if _, err := Plan(tasks); err == nil {
			t.Fatalf("accepted %v", tasks)
		}
	}
}

func TestBuildAndResume(t *testing.T) {
	cfg := runConfig(t)
	ignored := task("ignored")
	ignored.Ignore = "not supported"
	g, err := Plan([]Task{task("leaf", "mid"), task("mid", "root", "root"), task("root"), task("other"), ignored})
	if err != nil {
		t.Fatal(err)
	}
	var active, maxActive atomic.Int32
	gate := make(chan struct{})
	worker := func(ctx context.Context, id int, t Task, log io.Writer) error {
		count := active.Add(1)
		defer active.Add(-1)
		if count == 2 {
			maxActive.Store(count)
			close(gate)
		}
		select {
		case <-gate:
		case <-time.After(2 * time.Second):
			return errors.New("workers did not overlap")
		}
		fmt.Fprintln(log, t.Package)
		if t.Package == "root" {
			return errors.New("failed to compile")
		}
		return nil
	}
	n, err := g.Execute(t.Context(), cfg, worker)
	if err != nil || n != 3 || maxActive.Load() != 2 {
		t.Fatal(n, err, maxActive.Load())
	}
	s, err := build.Open(cfg.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b, err := s.Read("15amd64-default", "latest-done")
	if err != nil {
		t.Fatal(err)
	}
	if b.Active() || b.Ended == "" || b.Count("built") != 1 || b.Count("failed") != 1 || b.Count("skipped") != 2 || b.Count("ignored") != 1 || len(b.Rows()) != 5 {
		t.Fatal(b)
	}
	if chain := build.Chain(b.Chains(), "leaf"); !slices.Equal(chain, []string{"leaf", "mid", "root"}) {
		t.Fatal(chain)
	}
	if err := os.Remove(cfg.Root + "/15amd64-default/test/.poudriere.ports.built"); err != nil {
		t.Fatal(err)
	}
	cfg.Workers = 1
	n, err = g.Execute(t.Context(), cfg, func(context.Context, int, Task, io.Writer) error { panic("retried a terminal job") })
	if err != nil || n != 3 {
		t.Fatal(n, err)
	}
	b, err = s.Read("15amd64-default", "latest")
	if err != nil || len(b.Ports["built"]) != 1 || len(b.Jobs) != 1 {
		t.Fatal(b, err)
	}
	other, _ := Plan([]Task{task("other")})
	if _, err = other.Execute(t.Context(), cfg, worker); err == nil {
		t.Fatal("changed plan allowed")
	}
}

func TestInterrupted(t *testing.T) {
	cfg := runConfig(t)
	closed := 0
	cfg.Builders.Close = func() error { closed++; return nil }
	cfg.Repository.Publish = func(context.Context, map[string]bool) error {
		if closed != 3 {
			t.Fatalf("finalized after %d worker teardowns", closed)
		}
		return nil
	}
	g, err := Plan([]Task{task("one"), task("two", "one")})
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	_, err = g.Execute(ctx, cfg, func(_ context.Context, _ int, task Task, w io.Writer) error {
		if task.Package == "two" {
			cancel()
		}
		return nil
	})
	if !errors.Is(err, context.Canceled) || closed != 1 {
		t.Fatal(err, closed)
	}
	s, err := build.Open(cfg.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b, err := s.Read("15amd64-default", "latest")
	if err != nil || b.Status != "stopped:sigterm:" || b.Count("built") != 1 {
		t.Fatal(b, err)
	}
	_, err = g.Execute(t.Context(), cfg, func(context.Context, int, Task, io.Writer) error { panic("crash") })
	if err == nil || closed != 2 {
		t.Fatal("worker crash or cleanup not handled", err, closed)
	}
	_, err = g.Execute(t.Context(), cfg, func(_ context.Context, _ int, t Task, _ io.Writer) error {
		if t.Package != "two" {
			panic("rebuilding completed package")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	b, err = s.Read("15amd64-default", "latest-done")
	if err != nil || b.Count("built") != 2 || b.Active() {
		t.Fatal(b, err)
	}
}

func TestMasterLock(t *testing.T) {
	cfg := runConfig(t)
	g, _ := Plan([]Task{task("one")})
	_, err := g.Execute(t.Context(), cfg, func(ctx context.Context, _ int, _ Task, _ io.Writer) error {
		_, e := g.Execute(ctx, cfg, func(context.Context, int, Task, io.Writer) error { return nil })
		if e == nil {
			return ErrBuilder
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestPendingRuntimeThroughCachedPackages(t *testing.T) {
	tool, lib := task("tool"), task("lib")
	a, b := task("a", "tool", "lib"), task("b", "a")
	a.Runtime, b.Runtime = []string{"lib"}, []string{"a"}
	consumer := task("consumer", "b")
	consumer.RequiredBy, tool.RequiredBy = "listed", a.Origin
	full, err := Plan([]Task{tool, lib, a, b, consumer})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := full.Incremental(func(t Task) bool {
		return t.Package == "a" || t.Package == "b"
	}, true)
	if err != nil {
		t.Fatal(err)
	}
	trimmed, err := pending.Trim(full)
	if err != nil {
		t.Fatal(err)
	}
	for _, g := range []*Graph{pending, trimmed} {
		if got := g.tasks["consumer"].Deps; !slices.Equal(got, []string{"lib"}) {
			t.Errorf("consumer must wait for lib alone, got %v", got)
		}
	}
}

func TestTrimThroughCachedJob(t *testing.T) {
	a, b, c := task("tool"), task("runtime"), task("consumer", "tool", "runtime")
	a.RequiredBy, b.RequiredBy, c.RequiredBy = c.Origin, c.Origin, "listed"
	c.Runtime = []string{"runtime"}
	full, err := Plan([]Task{a, b, c})
	if err != nil {
		t.Fatal(err)
	}
	pending, err := full.Incremental(func(t Task) bool { return t.Package == "consumer" }, true)
	if err != nil {
		t.Fatal(err)
	}
	got, err := pending.Trim(full)
	if err != nil || !slices.Equal(got.Packages(), []string{"runtime"}) {
		t.Fatal(got, err)
	}
}

func TestDryJournal(t *testing.T) {
	a, b := task("a"), task("b", "a")
	a.RequiredBy = b.Origin
	b.RequiredBy = "listed"
	g, err := Plan([]Task{a, b})
	if err != nil {
		t.Fatal(err)
	}
	c := runConfig(t)
	c.Dry = true
	c.TrackRemaining = true
	count, err := g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error {
		return ErrBuilder
	})
	if err != nil || count != 0 {
		t.Fatal(count, err)
	}
	master := c.Root + "/15amd64-default"
	if _, err := os.Readlink(master + "/latest-done"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for field, want := range map[string]string{"ports.queued": "devel/a a devel/b\ndevel/b b listed\n", "ports.remaining": "a ready-to-run\nb waiting-on-dependency\n", "stats_tobuild": "2\n"} {
		data, err := os.ReadFile(master + "/latest/.poudriere." + field)
		if err != nil || string(data) != want {
			t.Errorf("%s %q %v", field, data, err)
		}
	}
}

func TestInspectedResumesAsSuccess(t *testing.T) {
	cfg := runConfig(t)
	g, err := Plan([]Task{task("lib"), task("app", "lib")})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	for i := 0; i < 2; i++ {
		n, err := g.Execute(t.Context(), cfg, func(_ context.Context, _ int, task Task, _ io.Writer) error {
			calls++
			if task.Package == "lib" {
				return ErrInspected
			}
			return nil
		})
		if n != 0 || err != nil || calls != 2 {
			t.Fatal(n, err, calls)
		}
		s, err := build.Open(cfg.Root)
		if err != nil {
			t.Fatal(err)
		}
		b, err := s.Read("15amd64-default", "latest-done")
		s.Close()
		if err != nil || b.Count("inspected") != 1 || b.Count("built") != 1 || b.Remaining() != 0 || len(b.Rows()) != 2 {
			t.Fatal(b, err)
		}
	}
}

func TestLostCompletion(t *testing.T) {
	cfg := runConfig(t)
	g, err := Plan([]Task{task("lib"), task("consumer", "lib")})
	if err != nil {
		t.Fatal(err)
	}
	cfg.Repository.Publish = func(_ context.Context, packages map[string]bool) error {
		if !packages["lib"] || packages["consumer"] {
			t.Errorf("published packages: %v", packages)
		}
		return nil
	}
	var runs atomic.Int32
	for range 2 {
		n, err := g.Execute(t.Context(), cfg, func(context.Context, int, Task, io.Writer) error {
			runs.Add(1)
			return &PhaseFailure{Phase: "build_port_done", Err: errors.New("worker exited")}
		})
		if err != nil || n != 2 || runs.Load() != 1 {
			t.Fatalf("failed and skipped=%d, runs=%d, err=%v", n, runs.Load(), err)
		}
		dir := cfg.Root + "/15amd64-default/test/"
		for category, want := range map[string]string{
			"built":   "devel/lib lib ",
			"failed":  "devel/lib lib build_port_done  ",
			"skipped": "devel/consumer consumer lib",
		} {
			data, err := os.ReadFile(dir + ".poudriere.ports." + category)
			if category != "skipped" {
				_, elapsed, _ := strings.Cut(string(data), want)
				if _, e := strconv.Atoi(strings.TrimSpace(elapsed)); e != nil {
					t.Fatal(e)
				}
				want += strings.TrimSpace(elapsed)
			}
			if err != nil || string(data) != want+"\n" {
				t.Fatalf("%s: got %q, %v", category, data, err)
			}
		}
		for _, category := range []string{"errors", "built"} {
			link, err := os.Readlink(dir + "logs/" + category + "/lib.log")
			if err != nil || link != "../lib.log" {
				t.Fatal(category, link, err)
			}
		}
	}
}

// Poudriere -k records a QA failure and still satisfies reverse dependencies.
// A stop after collection must preserve both facts for the next invocation.
func TestNonfatalQAResume(t *testing.T) {
	cfg := runConfig(t)
	cfg.Workers = 1
	g, err := Plan([]Task{task("lib"), task("app", "lib")})
	if err != nil {
		t.Fatal(err)
	}
	first := true
	finalized := 0
	cfg.Repository.Publish = func(_ context.Context, available map[string]bool) error {
		finalized++
		if !available["lib"] || !available["app"] {
			return fmt.Errorf("missing available outputs: %v", available)
		}
		return nil
	}
	worker := func(_ context.Context, _ int, job Task, _ io.Writer) error {
		if job.Package == "lib" {
			if !first {
				return errors.Join(ErrBuilder, errors.New("retried completed package"))
			}
			return &PhaseFailure{Phase: "check-plist", Err: errors.New("bad plist"), PackageReady: true}
		}
		if first {
			return ErrBuilder
		}
		return nil
	}
	if _, err := g.Execute(t.Context(), cfg, worker); !errors.Is(err, ErrBuilder) || finalized != 0 {
		t.Fatal(err, finalized)
	}
	first = false
	for _, skip := range []bool{false, true} {
		cfg.SkipCommitOnFailure = skip
		n, e := g.Execute(t.Context(), cfg, worker)
		if e != nil || n != 1 || finalized != 1 {
			t.Fatal(skip, n, e, finalized)
		}
	}
	s, err := build.Open(cfg.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	b, err := s.Read("15amd64-default", "latest-done")
	if err != nil || b.Count("failed") != 1 || b.Count("built") != 1 || b.Count("skipped") != 0 {
		t.Fatal(b, err)
	}
}

func TestDefaultFlavorNames(t *testing.T) {
	for _, origin := range []string{"misc/demo", "misc/demo@regular"} {
		task := Task{Origin: origin, DefaultFlavor: "regular", Package: "demo-1", Subpackage: "extra", Subpackages: map[string]string{"extra": "demo-extra-1"}}
		name, pkg := task.Display()
		if name != "misc/demo@regular~extra" || pkg != "demo-extra-1" || task.Requester() != "misc/demo~extra" {
			t.Error(name, pkg, task.Requester())
		}
	}
}

func TestOptionalFlavorAndLogTrailers(t *testing.T) {
	for _, dry := range []bool{true, false} {
		c := runConfig(t)
		c.Dry, c.LogsForIgnored = dry, true
		ignored := task("unavailable")
		ignored.Ignore = "unsupported"
		extra := task("extra", "unavailable")
		extra.OptionalFlavor = true
		extra.Origin = "misc/leaf@other"
		g, err := Plan([]Task{extra, ignored, task("default", "unavailable"), task("ok"), task("bad")})
		if err != nil {
			t.Fatal(err)
		}
		count, err := g.Execute(t.Context(), c, func(_ context.Context, _ int, job Task, out io.Writer) error {
			if job.Package == "bad" {
				return errors.New("failure")
			}
			return nil
		})
		if err != nil || !dry && count != 2 {
			t.Fatal(count, err)
		}
		dir := c.Root + "/15amd64-default/test/"
		check := func(path, part string) {
			t.Helper()
			b, err := os.ReadFile(dir + path)
			if err != nil || !strings.Contains(string(b), part) {
				t.Fatalf("%s: %s %v", path, b, err)
			}
		}
		check(".poudriere.ports.ignored", "misc/leaf@other extra Dependent port devel/unavailable | unavailable ignored")
		check(".poudriere.ports.skipped", "devel/default default unavailable")
		if !dry {
			check("logs/ok.log", "build of devel/ok | ok ended at")
			check("logs/bad.log", "!!! build failure encountered !!!")
			check("logs/extra.log", "build of misc/leaf@other | extra ended at")
		}
	}
}

func TestPlanningFailureHistory(t *testing.T) {
	c := runConfig(t)
	c.Dry = true
	if err := c.PlanningFailed(t.Context(), "metadata"); err != nil {
		t.Fatal(err)
	}
	dir := c.Root + "/15amd64-default/"
	for _, sub := range []string{"built", "errors", "fetched", "ignored"} {
		if x, err := os.ReadDir(dir + "latest/logs/" + sub); err != nil || len(x) != 0 {
			t.Fatal(sub, x, err)
		}
	}
	if _, err := os.Lstat(dir + "latest-done"); !os.IsNotExist(err) {
		t.Fatalf("published failed plan: %v", err)
	}
	g, _ := Plan([]Task{task("retry")})
	c.Dry = false
	n, err := g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { return nil })
	if err != nil || n != 0 {
		t.Fatal(err, n)
	}
	if err := c.PlanningFailed(t.Context(), "unrelated"); err != nil {
		t.Fatal(err)
	}
	if s, err := os.ReadFile(dir + "latest/.poudriere.status"); err != nil || string(s) != "stopped:done:\n" {
		t.Fatal(err, string(s))
	}
}

func TestForcedBootstrapKeepsBuildOnlyConsumers(t *testing.T) {
	bootstrap := Task{Origin: "ports-mgmt/pkg", Package: "pkg-1"}
	runtime := task("consumer", "pkg-1")
	runtime.Runtime = []string{"pkg-1"}
	full, _ := Plan([]Task{bootstrap, task("port", "pkg-1"), runtime})
	pending, err := full.Pending(func(t Task) bool { return t.Package != "pkg-1" })
	if err != nil || !slices.Equal(pending.Packages(), []string{"pkg-1", "consumer"}) {
		t.Fatal(pending, err)
	}
}

func TestNoCommitKeepsLatestDone(t *testing.T) {
	c := runConfig(t)
	g, _ := Plan(nil)
	for _, name := range []string{"published", "pending"} {
		c.Name = name
		c.NoCommit = name == "pending"
		if _, err := g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { return nil }); err != nil {
			t.Fatal(err)
		}
	}
	for alias, want := range map[string]string{"latest": "pending", "latest-done": "published"} {
		if got, err := os.Readlink(c.Root + "/15amd64-default/" + alias); err != nil || got != want {
			t.Fatal(alias, got, err)
		}
	}
}

func TestTestportDependencyFailure(t *testing.T) {
	c := runConfig(t)
	c.Testport = true
	target := task("target", "a", "b")
	target.Test = true
	g, err := Plan([]Task{task("a"), task("b"), target})
	if err != nil {
		t.Fatal(err)
	}
	published := false
	c.Repository.Publish = func(context.Context, map[string]bool) error { published = true; return nil }
	var tested atomic.Bool
	count, err := g.Execute(t.Context(), c, func(_ context.Context, _ int, job Task, _ io.Writer) error {
		if job.Package == "b" {
			return errors.New("failed dependency")
		}
		if job.Test {
			tested.Store(true)
		}
		return nil
	})
	if err != nil || count == 0 || published || tested.Load() {
		t.Fatal(count, err, published, tested.Load())
	}
	store, err := build.Open(c.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	s, err := store.Summary("15amd64-default", c.Name)
	if err != nil || s.Remaining() != 0 || s.Count("skipped") != 1 {
		t.Fatal(s, err)
	}
}

func TestTestportSnapshotWithoutDependencyBuilds(t *testing.T) {
	c := runConfig(t)
	c.Testport = true
	target := task("target")
	target.Test = true
	g, err := Plan([]Task{target})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	c.Hook = func(name string, _ int, args ...string) error {
		if name == "start_builders" || name == "build_queue" {
			order = append(order, name+" "+args[0])
		}
		return nil
	}
	c.Builders.Snapshot = func(context.Context) error {
		order = append(order, "snapshot")
		return nil
	}
	c.Builders.Start = func(context.Context, int) error { return errors.New("reopened dependency pool") }
	count, err := g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error {
		order = append(order, "target")
		return nil
	})
	want := []string{"start_builders start", "snapshot", "start_builders stop", "build_queue start", "target", "build_queue stop"}
	if err != nil || count != 0 || !slices.Equal(order, want) {
		t.Fatal(order, count, err)
	}
}

func TestTestportPublishesBeforeTesting(t *testing.T) {
	c := runConfig(t)
	c.Testport = true
	c.SkipCommitOnFailure = true
	target := task("target", "dep")
	target.Test = true
	g, err := Plan([]Task{task("dep"), target})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	c.Builders.Snapshot = func(context.Context) error {
		order = append(order, "snapshot")
		return nil
	}
	c.Builders.Close = func() error { order = append(order, "drain"); return nil }
	c.Repository.Publish = func(_ context.Context, built map[string]bool) error {
		if !built["dep"] || built["target"] {
			t.Fatal(built)
		}
		order = append(order, "publish")
		return nil
	}
	count, err := g.Execute(t.Context(), c, func(_ context.Context, _ int, job Task, _ io.Writer) error {
		order = append(order, job.Package)
		if job.Test {
			return errors.New("QA failure")
		}
		return nil
	})
	if err != nil || count != 1 || !slices.Equal(order, []string{"snapshot", "dep", "drain", "publish", "target"}) {
		t.Fatal(order, count, err)
	}
}
