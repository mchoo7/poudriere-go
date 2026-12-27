package web

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"poudriere/internal/build"
	"poudriere/internal/engine"
	"poudriere/internal/storage"
)

func BenchmarkPortPage(b *testing.B) {
	root := b.TempDir()
	dir := filepath.Join(root, "j-default", "one")
	if err := os.MkdirAll(dir, 0755); err != nil {
		b.Fatal(err)
	}
	var lines strings.Builder
	for i := 0; i < 30000; i++ {
		fmt.Fprintf(&lines, "category/port%d port%d-1 listed\n", i, i)
	}
	for key, val := range map[string]string{"status": "parallel_build:", "buildname": "one", "ports.queued": lines.String(), "ports.tobuild": lines.String(), "stats_queued": "30000"} {
		if err := os.WriteFile(filepath.Join(dir, ".poudriere."+key), []byte(val), 0644); err != nil {
			b.Fatal(err)
		}
	}
	benchPage(b, root)
}

func benchPage(b *testing.B, root string) {
	s, err := build.Open(root)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	app, err := New(s)
	if err != nil {
		b.Fatal(err)
	}
	req := httptest.NewRequest("GET", "/api/v1/ports?mastername=j-default&build=one&size=25&page=3&sort=package", nil)
	b.ResetTimer()
	for range b.N {
		w := httptest.NewRecorder()
		app.ServeHTTP(w, req)
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"total":30000`) {
			b.Fatal(w.Code, w.Body)
		}
	}
}

func BenchmarkIndexedPortPage(b *testing.B) {
	root := b.TempDir()
	dir := filepath.Join(root, "j-default", "one")
	if err := os.MkdirAll(dir, 0755); err != nil {
		b.Fatal(err)
	}
	db, err := storage.Open(root, "j-default", true)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	p := storage.Plan{Name: "one", Token: strings.Repeat("e", 32), Jail: "j", Tree: "default", Workers: 1}
	for i := 0; i < 30000; i++ {
		name := fmt.Sprintf("port%d-1", i)
		p.Jobs = append(p.Jobs, storage.Job{Producer: name, Package: name, Origin: fmt.Sprintf("category/port%d", i), Reason: "listed", ToBuild: true})
	}
	if _, _, err = db.Start(p, nil); err != nil {
		b.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(dir, storage.Marker), []byte(p.Token), 0644); err != nil {
		b.Fatal(err)
	}
	benchPage(b, root)
}

func TestSQLConsoleAndFileFallback(t *testing.T) {
	root := t.TempDir()
	run := engine.Run{Root: root, Jail: "j", Tree: "default", Name: "one", Workers: 1}
	master := "j-default"
	g, err := engine.Plan([]engine.Task{{Package: "lib", Origin: "devel/lib@tiny"}, {Package: "leaf", Origin: "misc/leaf", Deps: []string{"lib"}}, {Package: "parent", Origin: "misc/parent", Deps: []string{"leaf"}}, {Package: "good", Origin: "misc/good"}})
	if err != nil {
		t.Fatal(err)
	}
	n, err := g.Execute(t.Context(), run, func(ctx context.Context, id int, task engine.Task, log io.Writer) error {
		if e := engine.SetPhase(ctx, "configure"); e != nil {
			return e
		}
		fmt.Fprintln(log, "configure output")
		if e := engine.SetPhase(ctx, "build"); e != nil {
			return e
		}
		fmt.Fprintln(log, "build output")
		if task.Package == "lib" {
			return errors.New("compiler")
		}
		return nil
	})
	if err != nil || n != 3 {
		t.Fatal(n, err)
	}
	s, err := build.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	app, err := New(s)
	if err != nil {
		t.Fatal(err)
	}
	get := func(path string) string {
		w := httptest.NewRecorder()
		app.ServeHTTP(w, httptest.NewRequest("GET", path, nil))
		if w.Code != 200 {
			t.Fatalf("%s %d %s", path, w.Code, w.Body)
		}
		return w.Body.String()
	}
	b, err := s.Read(master, "one")
	if err != nil {
		t.Fatal(err)
	}
	page, ok := s.PortPage(master, "latest", "", "", "", 1, 25, true)
	if !ok || !reflect.DeepEqual(page.Rows, b.Rows()) || !reflect.DeepEqual(b.Chains(), page.Chains) {
		t.Fatalf("indexed=%+v legacy=%+v chains=%v", page, b.Rows(), b.Chains())
	}
	if !strings.Contains(get("/build.html?mastername=j-default"), "leaf") {
		t.Fatal("empty page")
	}
	if id, _, ok := s.Changes(master, "latest", 0); !ok || id == 0 {
		t.Fatal(id, ok)
	}
	if !strings.Contains(get("/log?mastername=j-default&file=lib.log"), "Build attempts") {
		t.Fatal("missing phases")
	}
	phases := s.LogPhases(master, "one", "lib.log", 10000)
	if len(phases) != 3 {
		t.Fatal(phases)
	}
	if got := get(fmt.Sprintf("/data/j-default/one/logs/lib.log?phase=%d", phases[1].ID)); got != "configure output\n" {
		t.Fatal(got)
	}
	if history, ok := s.HistoryPage(master, "failed", "one", "name", 1, 25); !ok || history.Total != 1 || history.Failed != 1 || len(history.Builds) != 1 {
		t.Fatalf("SQL history %+v %v", history, ok)
	}
	if history, ok := s.HistoryPage("", "", "", "", 1, 25); !ok || history.Total != 1 {
		t.Fatal(history, ok)
	}
	if page.Details["lib"].FailurePhase != phases[2].ID || page.Details["lib"].Failure != "compiler" || page.Rows[0].Elapsed == "" || page.Rows[0].Error != "" {
		t.Fatal(page.Details, phases)
	}
	if got := get("/data/j-default/one/logs/lib.log?attempt=latest"); !strings.Contains(got, "configure output") || !strings.Contains(got, "build output") {
		t.Fatal(got)
	}
	if got := get("/api/v1/plan?mastername=j-default&q=parent"); !strings.Contains(got, `"build_dependencies":["leaf"]`) {
		t.Fatal(got)
	}
	if got := get("/api/v1/runs?mastername=j-default"); !strings.Contains(got, `"state":"completed"`) {
		t.Fatal(got)
	}
	if got := get("/api/v1/trends?status=failed"); !strings.Contains(got, `"origin":"devel/lib"`) {
		t.Fatal(got)
	}
	if !strings.Contains(get("/trends?q=lib"), "devel/lib") {
		t.Fatal("missing trends")
	}
	for _, path := range []string{"/build.html?mastername=j-default", "/history", "/"} {
		var hashes []string
		for n := range 2 {
			req := httptest.NewRequest("GET", path, nil)
			req.Header.Set("X-Poudriere-Rows", "initial "+strings.Join(hashes, " "))
			req.Header.Set("X-Poudriere-Build", "one")
			w := httptest.NewRecorder()
			app.ServeHTTP(w, req)
			var response delta
			if err = json.Unmarshal(w.Body.Bytes(), &response); err != nil || len(response.Order) == 0 {
				t.Fatal(path, err, w.Body.String())
			}
			if n == 0 {
				if len(response.Changed) != len(response.Order)+2 {
					t.Fatal(response)
				}
				hashes = append(response.Order, response.Summary, response.Pager)
			} else if len(response.Changed) > 0 {
				t.Fatal("resent unchanged rows", response)
			}
		}
	}
	// An empty filter result still uses a delta, so the next match can
	// populate the table without replacing the page or the search form.
	req := httptest.NewRequest("GET", "/build.html?mastername=j-default&q=no-match", nil)
	req.Header.Set("X-Poudriere-Rows", "initial")
	req.Header.Set("X-Poudriere-Build", "one")
	w := httptest.NewRecorder()
	app.ServeHTTP(w, req)
	var empty delta
	if err := json.Unmarshal(w.Body.Bytes(), &empty); err != nil || empty.Order == nil || len(empty.Order) != 0 || empty.Count != "0" {
		t.Fatal(w.Body.String(), err)
	}
	inputs := []string{"", "&status=failed", "&sort=-impact", "&sort=package&page=2&size=2", "&q=tInY", "&q=blocked", "&q=devel", "&status=queued", "&sort=elapsed"}
	saved := map[string]string{}
	for _, q := range inputs {
		saved[q] = get("/api/v1/ports?mastername=j-default" + q)
	}
	marker := filepath.Join(root, master, "one", storage.Marker)
	if err = os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	for _, q := range inputs {
		if got := get("/api/v1/ports?mastername=j-default" + q); got != saved[q] {
			t.Errorf("q=%q\n%s\n%s", q, saved[q], got)
		}
	}
}

func TestTrackedPreviewAndResume(t *testing.T) {
	root := t.TempDir()
	c := engine.Run{Root: root, Jail: "j", Tree: "t", Name: "preview", RunOptions: engine.RunOptions{Dry: true, TrackRemaining: true}, Workers: 2}
	g, err := engine.Plan([]engine.Task{{Package: "ignored", Origin: "cat/ignored", Ignore: "reason"}, {Package: "blocked", Origin: "cat/blocked", Deps: []string{"ignored"}}, {Package: "ready", Origin: "cat/ready"}, {Package: "waiting", Origin: "cat/waiting", Deps: []string{"ready"}}})
	if err != nil {
		t.Fatal(err)
	}
	store, err := build.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for _, dry := range []bool{true, false} {
		c.Dry = dry
		if _, err = g.Execute(t.Context(), c, func(context.Context, int, engine.Task, io.Writer) error { return nil }); err != nil {
			t.Fatal(err)
		}
		b, err := store.Read("j-t", c.Name)
		if err != nil {
			t.Fatal(err)
		}
		page, ok := store.PortPage("j-t", c.Name, "", "", "", 1, 25, true)
		if !ok || !reflect.DeepEqual(b.Rows(), page.Rows) {
			t.Fatalf("dry %v indexed=%+v fallback=%+v", dry, page.Rows, b.Rows())
		}
		if dry {
			for sort, want := range map[string]string{"origin": "ready", "-origin": "ignored"} {
				first, ok := store.PortPage("j-t", c.Name, "", "", sort, 1, 1, false)
				if !ok || len(first.Rows) != 1 || first.Rows[0].Package != want {
					t.Fatalf("tracked preview, sort=%s got %+v", sort, first.Rows)
				}
			}
		}
	}
}

func TestPortTrends(t *testing.T) {
	root := t.TempDir()
	store, err := build.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	for i, arch := range []string{"arm64", "amd64"} {
		master := arch + "-tree"
		db, err := storage.Open(root, master, true)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		for j, name := range []string{"old", "new"} {
			key := fmt.Sprintf("%032d", i*2+j)
			dir := filepath.Join(root, master, name)
			if err = os.MkdirAll(dir, 0755); err != nil {
				t.Fatal(err)
			}
			if err = os.WriteFile(filepath.Join(dir, storage.Marker), []byte(key), 0644); err != nil {
				t.Fatal(err)
			}
			p := storage.Plan{Inputs: storage.Inputs{Architecture: arch, Requested: []string{"cat/a"}}, Name: name, Token: key, Workers: 1, Started: int64(10 + j)}
			p.Jobs = []storage.Job{{Producer: "a", Origin: "cat/a", Package: "a-1", Reason: "dependency changed: b-1", ToBuild: true}}
			p.Resolved = append(p.Jobs, storage.Job{Producer: "b", Origin: "cat/b", Package: "b-1", Action: "reused"})
			r, _, err := db.Start(p, nil)
			if err != nil {
				t.Fatal(err)
			}
			o := storage.Result{Producer: "a", Kind: "built", Elapsed: 100 + j*25}
			if j == 1 && i == 0 {
				o.Kind, o.Detail = "failed", "package failure"
			}
			if err = r.BeginJob("a", 1, "logs/a-1.log", 0, 1); err != nil {
				t.Fatal(err)
			}
			if err = r.Commit(o, 0); err != nil {
				t.Fatal(err)
			}
			if err = r.Transition("completed", "stopped:done:", 1000); err != nil {
				t.Fatal(err)
			}
		}
	}
	tr, err := store.Trends("", "CAT", "new", "arm64")
	if err != nil || len(tr) != 1 || tr[0].Rate() != "50.0%" || tr[0].Latest != "new" || tr[0].Previous != "old" {
		t.Fatal(tr, err)
	}
	tr, err = store.Trends("", "", "slower", "")
	if err != nil || len(tr) != 1 || tr[0].Arch != "amd64" {
		t.Fatal(tr, err)
	}
	h, ok := store.HistoryPage("", "", "", "-name", 3, 1)
	if !ok || h.Total != 4 || len(h.Builds) != 1 || h.Builds[0].Name != "new" {
		t.Fatal(h, ok)
	}
	e, ok := store.Execution("arm64-tree", "new")
	if !ok || e.Reused != 1 || len(e.Requested) != 1 {
		t.Fatal(e, ok)
	}
}

func TestReportsUseDurableResults(t *testing.T) {
	root := t.TempDir()
	const master = "j-t"
	c := engine.Run{Root: root, Jail: "j", Tree: "t", Name: "one", Repository: engine.Repository{ABI: "FreeBSD:15:amd64"}, Workers: 1, RunOptions: engine.RunOptions{TrackRemaining: true, ClassifyFailure: true}}
	g, err := engine.Plan([]engine.Task{
		{Package: "a-1", Origin: "cat/a", Options: []string{"DOCS=on", "DEBUG=off"}, Distfiles: []string{"a.src", "b.src"}, Subpackages: map[string]string{"docs": "a-docs-1"}},
		{Package: "bad-2", Origin: "cat/bad"}, {Package: "skipped-1", Origin: "cat/skip", Deps: []string{"bad-2"}},
		{Package: "ignored-1", Origin: "cat/ignored", Ignore: "disabled"},
	})
	if err != nil {
		t.Fatal(err)
	}
	c.Repository.Verify = func(t engine.Task) (map[string]engine.Artifact, error) {
		return map[string]engine.Artifact{"a-1": {Digest: "abc", Size: 44}, "a-docs-1": {Digest: "def", Size: 77}}, nil
	}
	if _, err = g.Execute(t.Context(), c, func(ctx context.Context, id int, task engine.Task, log io.Writer) error {
		if task.Package == "bad-2" {
			fmt.Fprintln(log, "Checksum mismatch")
			return &engine.PhaseFailure{Phase: "fetch", Err: errors.New("download failed")}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	store, err := build.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	report, err := store.Read(master, c.Name)
	if err != nil {
		t.Fatal(err)
	}
	if len(report.Ports["queued"]) != 4 || len(report.Ports["tobuild"]) != 3 || report.Skipped["bad-2"] != 1 {
		t.Fatal(report)
	}
	dir := filepath.Join(root, master, c.Name)
	read := func() []byte {
		data, err := os.ReadFile(filepath.Join(dir, ".data.json"))
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	before := string(read())
	// Compare the actual independent legacy reader and exporter, then
	// corrupt those projections and make sure the DB still wins.
	marker := filepath.Join(dir, storage.Marker)
	if err = os.Rename(marker, marker+".off"); err != nil {
		t.Fatal(err)
	}
	if err = build.Publish("build", dir); err != nil || string(read()) != before {
		t.Fatalf("file and SQL report differ: %v\n%s\n%s", err, before, read())
	}
	if err = os.Rename(marker+".off", marker); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"stats_built", "ports.built", "ports.failed", "ports.skipped", "ports.queued", "ports.tobuild", "status", "buildname"} {
		if err = os.WriteFile(filepath.Join(dir, ".poudriere."+key), []byte("stale data\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err = os.Remove(filepath.Join(dir, ".data.json")); err != nil {
		t.Fatal(err)
	}
	if err = build.Publish("build", dir); err != nil || string(read()) != before {
		t.Fatalf("SQL re-export: %v\n%s", err, read())
	}
	if got, err := store.Read(master, "latest"); err != nil || !reflect.DeepEqual(got, report) {
		t.Fatal(got, err)
	}
	if err = os.WriteFile(filepath.Join(dir, ".data.mini.json"), []byte("obsolete\n"), 0644); err != nil {
		t.Fatal(err)
	}
	for kind, path := range map[string]string{"jail": filepath.Dir(dir), "top": root} {
		index := filepath.Join(path, ".data.json")
		want, err := os.ReadFile(index)
		if err != nil || !strings.Contains(string(want), `"failed":"1"`) {
			t.Fatal(kind, string(want), err)
		}
		if err = build.Publish(kind, path); err != nil {
			t.Fatal(err)
		}
		if got, err := os.ReadFile(index); err != nil || string(got) != string(want) {
			t.Fatal(kind, string(got), err)
		}
	}
	tr, err := store.Trends(master, "", "failed", "")
	if err != nil || len(tr) != 1 || tr[0].Reason != "download failed" || tr[0].Phase != "fetch" || tr[0].Class != "checksum" {
		t.Fatal(tr, err)
	}
	ports, total, ok := store.PlanPage(master, c.Name, "", "cat/a", 1, 1)
	if !ok || total != 1 || len(ports) != 1 {
		t.Fatal(ports, total, ok)
	}
	a := ports[0]
	if len(a.Archives) != 2 || a.Archives[1].Digest != "def" || a.Archives[1].Size == nil || *a.Archives[1].Size != 77 || a.Archives[1].ABI != c.Repository.ABI || a.Archives[1].Version != "1" || len(a.Options) != 2 || len(a.Distfiles) != 2 {
		t.Fatalf("incomplete plan %+v", a)
	}
	if err := store.RemoveBuild(master, c.Name, func(path string) error { return os.RemoveAll(filepath.Join(root, master, path)) }); err != nil {
		t.Fatal(err)
	}
	tr, err = store.Trends(master, "", "failed", "")
	if err != nil || len(tr) != 1 || tr[0].Reason != "download failed" || tr[0].Class != "checksum" {
		t.Fatal(tr, err)
	}
}
