package freebsd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"poudriere/internal/engine"
)

func TestMasterRunning(t *testing.T) {
	var list string
	p := Pool{cmd: func(_ context.Context, out, _ io.Writer, cmd string, args ...string) error {
		if cmd != jls || !slices.Equal(args, []string{"-d", "name"}) {
			t.Fatal(cmd, args)
		}
		_, err := io.WriteString(out, list)
		return err
	}}
	for suffix, want := range map[string]bool{"": true, "-n": true, "-job-01": true, "-job-123-n": true, "-job-01-n-dev": false, "-dev": false, "-job-x": false} {
		list = "j-tree-other\nj-tree" + suffix + "\nother-j-tree\n"
		if got, err := masterRunning(t.Context(), "j-tree", p.cmd); err != nil || got != want {
			t.Fatal(suffix, got, err)
		}
	}
}

func TestJailLifecycle(t *testing.T) {
	var calls []string
	var running bool
	p, err := newPool([]string{"builder01"}, func(ctx context.Context, out, stderr io.Writer, cmd string, args ...string) error {
		calls = append(calls, cmd+" "+strings.Join(args, " "))
		switch cmd {
		case jls:
			if running {
				fmt.Fprintln(out, "builder01")
			}
		case jexec:
			if slices.Contains(args, "/usr/ports/devel/git") {
				fmt.Fprint(out, "git-1\npkg:ports-mgmt/pkg x:devel/lib@tiny\n\n")
			} else if slices.Contains(args, "FLAVOR=tiny") {
				fmt.Fprint(out, "lib-1\npkg:ports-mgmt/pkg\n\n")
			} else if slices.Contains(args, "/usr/ports/ports-mgmt/pkg") {
				fmt.Fprint(out, "pkg-2\n\n\n")
			} else {
				return errors.New("make failed")
			}
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	g, err := p.Resolve(t.Context(), []string{"devel/git"}, true)
	if err != nil || !slices.Equal(g.Packages(), []string{"pkg-2", "lib-1", "git-1"}) {
		t.Fatal(err, calls)
	}
	if calls[1] != jail+" -c builder01" || calls[len(calls)-1] != jail+" -r builder01" {
		t.Fatal(calls)
	}
	err = p.Build(t.Context(), 1, engine.Task{Origin: "devel/missing", Test: true}, io.Discard)
	if err == nil || calls[len(calls)-1] != jail+" -r builder01" {
		t.Fatal("no cleanup after failure", calls)
	}
	running = true
	calls = nil
	if !errors.Is(p.Repo(t.Context()), engine.ErrBuilder) || len(calls) != 1 {
		t.Fatal("running jail touched", calls)
	}
}

func TestBuildPhaseSessions(t *testing.T) {
	var isolated []string
	p, err := newPool([]string{"test"}, func(context.Context, io.Writer, io.Writer, string, ...string) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	p.sessionCmd = func(_ context.Context, _, _ io.Writer, path string, args ...string) error {
		if path != jexec || args[0] != "test" || !slices.Contains(args, "/usr/bin/make") {
			t.Fatal(path, args)
		}
		isolated = append(isolated, args[len(args)-1])
		return nil
	}
	for _, phase := range []string{"extract", "configure", "build", "test", "stage", "package"} {
		if err := p.phase(t.Context(), "test", "devel/true", io.Discard, []string{"BATCH=yes", phase}); err != nil {
			t.Fatal(err)
		}
	}
	if !slices.Equal(isolated, []string{"configure", "build", "test"}) {
		t.Fatal(isolated)
	}
}

func TestCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	stopped := false
	p, _ := newPool([]string{"test"}, func(c context.Context, out, stderr io.Writer, cmd string, args ...string) error {
		if cmd == jexec {
			cancel()
			return ctx.Err()
		}
		if cmd == jail && args[0] == "-r" && c.Err() == nil {
			stopped = true
		}
		return nil
	})
	if err := p.Repo(ctx); err == nil || !stopped {
		t.Fatal(err, stopped)
	}
}

func TestParallelFlavorsAndSharedDependency(t *testing.T) {
	p, err := newPool([]string{"test"}, func(ctx context.Context, out, stderr io.Writer, bin string, args ...string) error {
		if bin != jexec {
			return nil
		}
		if slices.Contains(args, "${FLAVORS}") {
			fmt.Fprintln(out, "first other")
			return nil
		}
		for _, arg := range args {
			if strings.Contains(arg, "TEST_DEPENDS") || strings.Contains(arg, "_UNIFIED_DEPENDS") {
				return errors.New("unexpected test dependency query")
			}
		}
		switch {
		case slices.Contains(args, "/usr/ports/misc/shared"):
			fmt.Fprint(out, "shared-1\n\n\n")
		case slices.Contains(args, "FLAVOR=other"):
			fmt.Fprint(out, "misc-other-1\nx:misc/shared\n\n")
		case slices.Contains(args, "FLAVOR=first"):
			fmt.Fprint(out, "misc-first-1\nx:/usr/ports/misc/shared\n\n")
		default:
			return errors.New("unexpected metadata")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	g, err := p.Plan(t.Context(), Selection{Origins: []string{"misc/demo@all"}, Test: true, PrepareJobs: 2})
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(g.Packages(), []string{"shared-1", "misc-first-1", "misc-other-1"}) {
		t.Fatal(g.Packages())
	}
	tasks := g.Tasks()
	if tasks[0].Test || !tasks[1].Test || !tasks[2].Test {
		t.Fatal(tasks)
	}
}
