package engine

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"

	"poudriere/internal/build"
)

func TestMachineStats(t *testing.T) {
	if got := formatLoad("{ 3.95 8.19 5.20 }\n", 3); got != "(132%) 3.95 8.19 5.20" {
		t.Fatal(got)
	}
	if got := formatSwap("Device 1K-blocks Used Avail Capacity\n/dev/a 100 10 90 10%\n/dev/b 200 80 120 40%\nTotal 300 90 210 30%\n"); got != "30.00%" {
		t.Fatal(got)
	}
	if formatLoad("", 1) != "" || formatSwap("Device 1K-blocks Used\n") != "" {
		t.Fatal("missing stats")
	}
}

func TestLiveSnapshot(t *testing.T) {
	c := runConfig(t)
	c.JSONInterval = 10 * time.Millisecond
	c.Started = time.Now().Add(-5 * time.Second)
	g, err := Plan([]Task{task("consumer")})
	if err != nil {
		t.Fatal(err)
	}
	dir := c.Root + "/15amd64-default/test/"
	read := func() (b build.Build) {
		data, _ := os.ReadFile(dir + ".data.json")
		_ = json.Unmarshal(data, &b)
		return
	}
	seen := false
	_, err = g.Execute(t.Context(), c, func(ctx context.Context, _ int, _ Task, _ io.Writer) error {
		if err := SetPhase(ctx, "stage"); err != nil {
			return err
		}
		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			b := read()
			if len(b.Jobs) == 1 && b.Jobs[0].Status == "stage" && b.Jobs[0].Package == "consumer" &&
				build.Number(b.Snap["elapsed"]) >= 5 && build.Number(b.Snap["now"]) >= build.Number(b.Jobs[0].Started) {
				seen = true
				return nil
			}
			time.Sleep(5 * time.Millisecond)
		}
		return errors.New("live update missing")
	})
	final := read()
	if err != nil || !seen || final.Count("built") != 1 || final.Active() || len(final.Jobs) != 1 || final.Jobs[0].Status != "idle:" {
		t.Fatal(err, seen, final)
	}
	if runtime.GOOS == "freebsd" && (!strings.Contains(final.Snap["loadavg"], "%") || build.Number(final.Snap["now"]) > 1000000000) {
		t.Fatal(final.Snap)
	}
	before, err := os.ReadFile(dir + ".poudriere.status.journal%")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { return errors.New("reran completed port") }); err != nil {
		t.Fatal(err)
	}
	after, err := os.ReadFile(dir + ".poudriere.status.journal%")
	if err != nil || len(after) <= len(before) || !strings.HasPrefix(string(after), string(before)) {
		t.Fatal("lost journal on resume", err)
	}
}

func TestDisableJSON(t *testing.T) {
	c := runConfig(t)
	c.DisableJSON = true
	c.Dry = true
	g, _ := Plan([]Task{task("consumer")})
	if _, err := g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { return nil }); err != nil {
		t.Fatal(err)
	}
	dir := c.Root + "/15amd64-default/test/"
	for _, name := range []string{".data.json", ".data.mini.json"} {
		if f, e := os.Stat(dir + name); e != nil || f.Size() != 0 {
			t.Fatal(name, e)
		}
	}
	if _, err := os.Stat(dir + ".poudriere.snap_now"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(dir + ".poudriere.stats_queued"); err != nil || string(data) != "1\n" {
		t.Fatal(err, string(data))
	}
}
