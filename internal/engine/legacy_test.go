package engine

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func originalJournal(t *testing.T) (Run, *Graph, string) {
	t.Helper()
	c := runConfig(t)
	c.Set = "dev"
	dir := filepath.Join(c.Root, "15amd64-default-dev", c.Name)
	if err := os.MkdirAll(dir+"/logs", 0755); err != nil {
		t.Fatal(err)
	}
	sub := task("lib")
	sub.Subpackage = "docs"
	sub.Subpackages = map[string]string{"docs": "lib-docs"}
	sub.DefaultFlavor = "tiny"
	sub.ExpectedNames = map[string]string{"unused": "metadata"}
	tasks := []Task{sub, task("bad"), task("skipped", "bad"), task("ignored"), task("inspected"), task("fetched"), task("app", "lib", "fetched", "inspected"), task("blocked", "skipped")}
	g, err := Plan(tasks)
	if err != nil {
		t.Fatal(err)
	}
	for field, value := range map[string]string{
		"mastername": "15amd64-default-dev", "jailname": "15amd64", "ptname": "default", "setname": "dev", "buildname": "test", "started": "1700000000", "status": "stopped:sigterm:",
		"ports.built": "devel/lib@tiny~docs lib-docs 45", "ports.failed": "devel/bad bad configure compiler 18", "ports.skipped": "devel/skipped skipped bad", "ports.ignored": "devel/ignored ignored requires another system", "ports.inspected": "devel/inspected inspected no rebuild needed", "ports.fetched": "devel/fetched fetched",
	} {
		if err := os.WriteFile(dir+"/.poudriere."+field, []byte(value+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	return c, g, dir
}

func TestResumeOriginalJournal(t *testing.T) {
	c, g, dir := originalJournal(t)
	old, err := c.Legacy(g)
	if err != nil || len(old.Results) != 6 || old.Results["lib"].Elapsed != 45 || old.Results["bad"].Detail != "configure compiler" {
		t.Fatal(old, err)
	}
	c.Original = old
	jobs := 0
	run := func(ctx context.Context, id int, task Task, w io.Writer) error {
		if task.Package != "app" {
			return errors.New("retried a terminal or blocked port")
		}
		jobs++
		return nil
	}
	for range 2 {
		n, err := g.Execute(t.Context(), c, run)
		if err != nil || n != 3 || jobs != 1 {
			t.Fatal(n, jobs, err)
		}
		for k, want := range map[string]string{"stats_built": "2", "stats_skipped": "2", "started": "1700000000", "ports.failed": "devel/bad bad configure compiler 18", "ports.ignored": "devel/ignored ignored requires another system"} {
			data, err := os.ReadFile(dir + "/.poudriere." + k)
			if err != nil || string(data) != want+"\n" {
				t.Fatal(k, string(data), err)
			}
		}
		c.Original = nil
	}
}

func TestRejectInvalidOriginalJournalBeforeWriting(t *testing.T) {
	for _, field := range []string{"mastername", "ports.built", "ports.skipped", "ports.ignored", "ports.failed", "changed", "symlink"} {
		t.Run(field, func(t *testing.T) {
			c, g, dir := originalJournal(t)
			old, err := c.Legacy(g)
			if err != nil {
				t.Fatal(err)
			}
			c.Original = old
			if field == "symlink" {
				path := dir + "/.poudriere.ports.fetched"
				if err := os.Rename(path, path+".bak"); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(path+".bak", path); err != nil {
					t.Fatal(err)
				}
			} else {
				v := "wrong\n"
				if field == "changed" {
					field = "ports.built"
					v = "devel/lib@tiny~docs lib-docs 50\n"
				}
				if err := os.WriteFile(dir+"/.poudriere."+field, []byte(v), 0644); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { return nil }); err == nil {
				t.Fatal("invalid original accepted")
			}
			if _, err := os.Stat(dir + "/.plan.json"); !os.IsNotExist(err) {
				t.Fatal("created manifest", err)
			}
			if data, err := os.ReadFile(dir + "/.poudriere.ports.inspected"); err != nil || string(data) != "devel/inspected inspected no rebuild needed\n" {
				t.Fatal("overwrote projection", err)
			}
		})
	}
}

func TestResumePreservesOriginalOrder(t *testing.T) {
	c, g, dir := originalJournal(t)
	path := dir + "/.poudriere.ports.built"
	const lines = "devel/lib@tiny~docs lib-docs 45\ndevel/fetched fetched 1\n"
	if err := os.WriteFile(path, []byte(lines), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(dir + "/.poudriere.ports.fetched"); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(path); err != nil || !strings.HasPrefix(string(data), lines) {
		t.Fatal(string(data), err)
	}
}
