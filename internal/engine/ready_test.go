package engine

import (
	"bytes"
	"context"
	"io"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestReadyPriorities(t *testing.T) {
	var q readyQueue
	r := Run{RunOptions: RunOptions{Exclusive: []string{"llvm*", "gcc*"}, Boost: []string{"gcc*"}}}
	for _, pkg := range []string{"llvm17-1", "other-1", "gcc12-1"} {
		q.push(pkg, r)
	}
	if first := q.pop(); first != "gcc12-1" {
		t.Fatal(first)
	}
	if second := q.pop(); second != "other-1" {
		t.Fatal(second)
	}
	if q.pop() != "" {
		t.Fatal("exclusive builders overlapped")
	}
	q.release("gcc12-1")
	if next := q.pop(); next != "llvm17-1" {
		t.Fatal(next)
	}
}

func TestExclusiveFailureAndFetch(t *testing.T) {
	r := runConfig(t)
	r.Exclusive = []string{"heavy*"}
	g, err := Plan([]Task{task("heavyA-1"), task("heavyB-1"), task("heavyC-1", "heavyB-1")})
	if err != nil {
		t.Fatal(err)
	}
	var active atomic.Int32
	count, err := g.Execute(t.Context(), r, func(ctx context.Context, id int, task Task, w io.Writer) error {
		if active.Add(1) != 1 {
			t.Error("simultaneous exclusive jobs")
		}
		defer active.Add(-1)
		time.Sleep(time.Millisecond)
		if task.Package == "heavyA-1" {
			return io.ErrUnexpectedEOF
		}
		if task.Package == "heavyB-1" {
			return ErrFetched
		}
		return nil
	})
	if err != nil || count != 1 {
		t.Fatal(count, err)
	}
	for key, want := range map[string]string{"failed": "1", "built": "1", "fetched": "1", "skipped": "0"} {
		b, e := os.ReadFile(r.Root + "/15amd64-default/test/.poudriere.stats_" + key)
		if e != nil || strings.TrimSpace(string(b)) != want {
			t.Error(key, string(b), e)
		}
	}
}

func TestTimestampLog(t *testing.T) {
	var out bytes.Buffer
	dst := timestampLog{dst: &out, start: time.Now()}
	for _, s := range []string{"ab", "c\nd", "ef\n"} {
		if n, e := dst.Write([]byte(s)); e != nil || n != len(s) {
			t.Fatal(n, e)
		}
	}
	if out.String() != "[00:00:00] abc\n[00:00:00] def\n" {
		t.Error(out.String())
	}
}

func TestDependencyPriority(t *testing.T) {
	cfg := runConfig(t)
	cfg.Workers = 1
	cfg.Boost = []string{"tool"}
	cfg.BoostValue = 12
	g, err := Plan([]Task{task("short"), task("provider"), task("tool", "provider"), task("root"), task("middle", "root"), task("leaf", "middle")})
	if err != nil {
		t.Fatal(err)
	}
	var order []string
	n, err := g.Execute(t.Context(), cfg, func(_ context.Context, _ int, t Task, _ io.Writer) error {
		order = append(order, t.Package)
		return nil
	})
	if n != 0 || err != nil {
		t.Fatal(n, err)
	}
	if strings.Join(order[:4], " ") != "provider tool root middle" {
		t.Fatal(order)
	}
	path := cfg.Root + "/15amd64-default/test/.poudriere."
	scores, err := os.ReadFile(path + "pkg_deps_priority%")
	if err != nil || !strings.Contains(string(scores), "14 build:provider\n") || !strings.Contains(string(scores), "5 build:root\n") {
		t.Fatal(string(scores), err)
	}
}
