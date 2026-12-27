package engine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"poudriere/internal/build"
	"poudriere/internal/storage"
	"poudriere/internal/testutil"
)

func TestImportGoJournal(t *testing.T) {
	c := runConfig(t)
	master := "15amd64-default"
	g, err := Plan([]Task{task("a"), task("b", "a")})
	if err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(c.Root, master, c.Name)
	if err = os.MkdirAll(dir+"/.results", 0755); err != nil {
		t.Fatal(err)
	}
	write := func(file string, v any) {
		t.Helper()
		data, err := json.Marshal(v)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(dir, file), data, 0644); err != nil {
			t.Fatal(err)
		}
	}
	write(".plan.json", manifest{Master: master, Name: c.Name, Tasks: g.tasks, Started: 1700000000})
	write(".results/a", Outcome{Package: "a", Result: "built", Elapsed: 9})
	n, err := g.Execute(t.Context(), c, func(_ context.Context, _ int, job Task, _ io.Writer) error {
		if job.Package != "b" {
			return errors.New("ran a completed job")
		}
		return nil
	})
	if err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if _, err = os.Stat(dir + "/.results/b"); !os.IsNotExist(err) {
		t.Fatal("wrote an old outcome", err)
	}
	if b, err := os.ReadFile(dir + "/.poudriere.ports.built"); err != nil || !strings.HasPrefix(string(b), "devel/a a 9\n") {
		t.Fatal(string(b), err)
	}
	if err = os.Rename(dir+"/"+storage.Marker, dir+"/"+pendingMarker); err != nil {
		t.Fatal(err)
	}
	write(".results/a", false)
	if _, err = g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { panic("retried") }); err != nil {
		t.Fatal(err)
	}
}

func TestArchiveValidationBeforeResume(t *testing.T) {
	c := runConfig(t)
	want := "sum"
	c.Repository.Verify = func(job Task) (map[string]Artifact, error) {
		return map[string]Artifact{job.Package: {Digest: want}}, nil
	}
	g, err := Plan([]Task{task("a")})
	if err != nil {
		t.Fatal(err)
	}
	work := func(context.Context, int, Task, io.Writer) error { return nil }
	if _, err = g.Execute(t.Context(), c, work); err != nil {
		t.Fatal(err)
	}
	want = "tampered"
	if _, err = g.Execute(t.Context(), c, work); err == nil || !strings.Contains(err.Error(), "staged package changed") {
		t.Fatal(err)
	}
	db, err := storage.Open(c.Root, "15amd64-default", false)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err = db.QueryRow("SELECT count(*) FROM build_runs").Scan(&count); err != nil || count != 1 {
		t.Fatal(count, err)
	}
}

func TestRejectedArchiveRemainsQueued(t *testing.T) {
	c := runConfig(t)
	const master = "15amd64-default"
	c.Workers, c.TrackRemaining = 1, true
	bad := errors.New("archive verification failed")
	c.Repository.Verify = func(Task) (map[string]Artifact, error) { return nil, bad }
	g, err := Plan([]Task{task("a"), task("b", "a")})
	if err != nil {
		t.Fatal(err)
	}
	work := func(context.Context, int, Task, io.Writer) error { return nil }
	if _, err = g.Execute(t.Context(), c, work); !errors.Is(err, bad) {
		t.Fatal(err)
	}
	pending, err := os.ReadFile(filepath.Join(c.Root, master, c.Name, ".poudriere.ports.remaining"))
	if err != nil || string(pending) != "a ready-to-run\nb waiting-on-dependency\n" {
		t.Fatal(string(pending), err)
	}
	store, err := build.Open(c.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	b, err := store.Read(master, c.Name)
	if err != nil || b.Count("remaining") != 2 || b.Done() != 0 || len(b.Ports["remaining"]) != 2 || b.Ports["remaining"][0].Status != "ready-to-run" {
		t.Fatal(b, err)
	}
	c.Repository.Verify = func(job Task) (map[string]Artifact, error) {
		return map[string]Artifact{job.Package: {Digest: "verified"}}, nil
	}
	var discarded string
	c.Repository.DiscardOutput = func(job Task, _ []string) error { discarded = job.Package; return nil }
	if _, err = g.Execute(t.Context(), c, work); err != nil || discarded != "a" {
		t.Fatal(discarded, err)
	}
	if b, err = store.Read(master, c.Name); err != nil || b.Count("built") != 2 || b.Count("remaining") != 0 {
		t.Fatal(b, err)
	}
}

func TestRecoverPublicationAndLogclean(t *testing.T) {
	c := runConfig(t)
	master := "15amd64-default"
	dir := filepath.Join(c.Root, master)
	g, err := Plan([]Task{task("a")})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { return nil }); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(c.Root, master, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range []string{"latest", "latest-done"} {
		if err = os.Remove(filepath.Join(dir, name)); err != nil {
			t.Fatal(err)
		}
	}
	if _, err = db.Exec("UPDATE builds SET state='publishing',ended_at=NULL,status='committing:'; UPDATE build_runs SET state='publishing',ended_at=NULL"); err != nil {
		t.Fatal(err)
	}
	called := false
	c.Repository.Recover = func(name, token string) (bool, error) { called = true; return name == c.Name && len(token) == 32, nil }
	if err = c.Recover(master); err != nil || !called {
		t.Fatal(called, err)
	}
	if link, err := os.Readlink(dir + "/latest-done"); err != nil || link != c.Name {
		t.Fatal(link, err)
	}
	s, err := build.Open(c.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if err = s.RemoveBuild(master, c.Name, func(string) error { return os.ErrPermission }); !errors.Is(err, os.ErrPermission) {
		t.Fatal(err)
	}
	if b, err := s.Summary(master, c.Name); err != nil || b.Status != "stopped:done:" {
		t.Fatal(b, err)
	}
	if _, err = db.Exec("UPDATE builds SET deleting=1"); err != nil {
		t.Fatal(err)
	}
	if err = os.RemoveAll(filepath.Join(dir, c.Name)); err != nil {
		t.Fatal(err)
	}
	if err = c.Recover(master); err != nil {
		t.Fatal(err)
	}
	for _, table := range []string{"builds", "jobs", "job_attempts", "logs", "job_phases", "build_events", "build_stats", "resource_samples"} {
		var n int
		if err = db.QueryRow("SELECT count(*) FROM " + table).Scan(&n); err != nil || n != 0 {
			t.Fatal(table, n, err)
		}
	}
}

func TestKillLogclean(t *testing.T) {
	const master = "15amd64-default"
	root := testutil.Crash(t, func(root string, kill func()) {
		c := Run{Root: root, Workers: 2, Jail: "15amd64", Tree: "default", Name: "test"}
		g, err := Plan([]Task{task("a")})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { return nil }); err != nil {
			t.Fatal(err)
		}
		store, err := build.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		err = store.RemoveBuild(master, c.Name, func(path string) error {
			if err := os.RemoveAll(filepath.Join(root, master, path)); err != nil {
				return err
			}
			kill()
			return nil
		})
		t.Fatal(err)
	})
	c := runConfig(t)
	c.Root = root
	if err := c.Recover(master); err != nil {
		t.Fatal(err)
	}
	store, err := build.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if list, err := store.History(master); err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
	for _, link := range []string{"latest", "latest-done"} {
		if _, err = os.Lstat(filepath.Join(root, master, link)); !os.IsNotExist(err) {
			t.Fatal("stale link", link, err)
		}
	}
	tr, err := store.Trends(master, "", "", "")
	if err != nil || len(tr) != 1 || tr[0].CurrentFile != "" || tr[0].Result != "built" {
		t.Fatal(tr, err)
	}
}

// Compare the four synchronized files used by the previous journal with
// SQLite's two transactions and the optional cost of the compatibility writes.
// Exclude graph setup, compilation, log contents and archive verification.
func BenchmarkJobJournal(b *testing.B) {
	for _, mode := range []string{"DurableFiles", "SQLite", "SQLiteWithExports"} {
		b.Run(mode, func(b *testing.B) {
			root := b.TempDir()
			for _, path := range []string{".results", "logs/built"} {
				if err := os.MkdirAll(filepath.Join(root, path), 0755); err != nil {
					b.Fatal(err)
				}
			}
			r, err := os.OpenRoot(root)
			if err != nil {
				b.Fatal(err)
			}
			defer r.Close()
			p := storage.Plan{Name: "test", Token: "token", Workers: 1}
			var tasks []Task
			for i := range b.N {
				name := fmt.Sprintf("port%d-1", i)
				tasks = append(tasks, task(name))
				p.Jobs = append(p.Jobs, storage.Job{Package: name, Producer: name, Origin: "devel/" + name, ToBuild: true, Outputs: []string{name}})
			}
			g, err := Plan(tasks)
			if err != nil {
				b.Fatal(err)
			}
			j := journal{r: r, graph: g, active: map[string]bool{}, counts: map[string]int{}, done: map[string]Outcome{}}
			if mode != "DurableFiles" {
				db, err := storage.Open(root, "j-t", true)
				if err != nil {
					b.Fatal(err)
				}
				defer db.Close()
				j.session, _, err = db.Start(p, nil)
				if err != nil {
					b.Fatal(err)
				}
			}
			b.ResetTimer()
			for i, t := range tasks {
				o := Outcome{Package: t.Package, Result: "built", Elapsed: 1}
				switch mode {
				case "DurableFiles":
					data, err := json.Marshal(o)
					if err != nil {
						b.Fatal(err)
					}
					if err = j.put("status.01", "starting:"+t.Origin+":"+t.Package+":1:1"); err != nil {
						b.Fatal(err)
					}
					if err = writeAtomic(r, ".results/"+t.Package, data); err != nil {
						b.Fatal(err)
					}
					if err = j.project(o); err != nil {
						b.Fatal(err)
					}
					if err = j.put("stats_built", fmt.Sprint(i+1)); err != nil {
						b.Fatal(err)
					}
					if err = j.idle(1); err != nil {
						b.Fatal(err)
					}
				case "SQLite":
					if err = j.session.BeginJob(t.Package, 1, "logs/"+t.Package+".log", 0, 1); err != nil {
						b.Fatal(err)
					}
					if err = j.session.Commit(record(o), 0); err != nil {
						b.Fatal(err)
					}
				case "SQLiteWithExports":
					if err = j.start(1, t, 1); err != nil {
						b.Fatal(err)
					}
					if err = j.commit(o, 1); err != nil {
						b.Fatal(err)
					}
					if err = j.idle(1); err != nil {
						b.Fatal(err)
					}
				}
			}
			b.StopTimer()
		})
	}
}

func TestKillPlanning(t *testing.T) {
	const master = "15amd64-default"
	root := testutil.Crash(t, func(root string, kill func()) {
		c := Run{Root: root, Workers: 2, Jail: "15amd64", Tree: "default", Name: "test"}
		if _, err := c.BeginPlanning(); err != nil {
			t.Fatal(err)
		}
		store, err := build.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		if h, ok := store.Execution(master, "latest"); !ok || len(h.Runs) != 1 || h.Runs[0].State != "planning" {
			t.Fatal(h, ok)
		}
		if err = c.Recover(master); err == nil {
			t.Fatal("concurrent recovery")
		}
		kill()
	})
	c := runConfig(t)
	c.Root = root
	if err := c.Recover(master); err != nil {
		t.Fatal(err)
	}
	g, _ := Plan([]Task{task("a")})
	if _, err := g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { return nil }); err != nil {
		t.Fatal(err)
	}
	store, err := build.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	if h, ok := store.Execution(master, c.Name); !ok || len(h.Runs) != 2 || h.Runs[0].State != "crashed" || h.Runs[1].State != "completed" {
		t.Fatal(h, ok)
	}
}

func TestKillWorkerAndResume(t *testing.T) {
	const master = "15amd64-default"
	g, _ := Plan([]Task{task("a")})
	root := testutil.Crash(t, func(root string, kill func()) {
		c := Run{Root: root, Workers: 2, Jail: "15amd64", Tree: "default", Name: "test"}
		finish, err := c.BeginPlanning()
		if err != nil {
			t.Fatal(err)
		}
		defer finish(t.Context(), nil)
		_, err = g.Execute(t.Context(), c, func(ctx context.Context, id int, task Task, log io.Writer) error {
			if _, err := io.WriteString(log, "first attempt\n"); err != nil {
				return err
			}
			kill()
			return nil
		})
		t.Fatal(err)
	})
	c := runConfig(t)
	c.Root = root
	if err := c.Recover(master); err != nil {
		t.Fatal(err)
	}
	discarded := false
	c.Repository.DiscardOutput = func(task Task, names []string) error {
		discarded = task.Package == "a" && len(names) == 1 && names[0] == "a"
		return nil
	}
	if _, err := g.Execute(t.Context(), c, func(ctx context.Context, id int, task Task, log io.Writer) error {
		if !discarded {
			return errors.New("uncommitted archive still present")
		}
		_, err := io.WriteString(log, "second attempt\n")
		return err
	}); err != nil || !discarded {
		t.Fatal(err, discarded)
	}
	store, err := build.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	log, err := os.ReadFile(filepath.Join(root, master, c.Name, "logs/a.log"))
	if err != nil {
		t.Fatal(err)
	}
	phases := store.LogPhases(master, c.Name, "a.log", int64(len(log)))
	if len(phases) < 2 || phases[0].State != "interrupted" {
		t.Fatal(phases)
	}
	start, end, ok := build.LogRange(phases, "", "latest")
	if !ok || start != phases[0].End || strings.Contains(string(log[start:end]), "first attempt") || !strings.Contains(string(log[start:end]), "second attempt") {
		t.Fatal(phases, string(log))
	}
	if h, ok := store.Execution(master, c.Name); !ok || len(h.Runs) != 2 {
		t.Fatal(h, ok)
	}
}

func TestRecoverInterruptedExport(t *testing.T) {
	c := runConfig(t)
	c.TrackRemaining = true
	const master = "15amd64-default"
	g, _ := Plan([]Task{task("a")})
	if _, err := g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { return nil }); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(c.Root, master, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("UPDATE builds SET export_pending=1"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(c.Root, master)
	for _, p := range []string{"latest-done", c.Name + "/.poudriere.ports.queued", c.Name + "/.poudriere.ports.tobuild", c.Name + "/.poudriere.ports.remaining", c.Name + "/.poudriere.ports.built", c.Name + "/.poudriere.stats_built", c.Name + "/logs/built/a.log"} {
		if err = os.Remove(filepath.Join(path, p)); err != nil {
			t.Fatal(err)
		}
	}
	if err = c.Recover(master); err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"queued": "devel/a a listed\n", "tobuild": "devel/a a listed\n", "remaining": ""} {
		if data, e := os.ReadFile(path + "/latest-done/.poudriere.ports." + k); e != nil || string(data) != want {
			t.Fatal(k, string(data), e)
		}
	}
	if link, err := os.Readlink(path + "/latest-done"); err != nil || link != c.Name {
		t.Fatal(link, err)
	}
	if b, err := os.ReadFile(path + "/latest-done/.poudriere.stats_built"); err != nil || string(b) != "1\n" {
		t.Fatal(string(b), err)
	}
	if _, err = os.Stat(path + "/latest-done/logs/built/a.log"); err != nil {
		t.Fatal(err)
	}
}

func TestCleanupWithReusedName(t *testing.T) {
	const master = "15amd64-default"
	c := runConfig(t)
	g, _ := Plan([]Task{task("a")})
	if _, err := g.Execute(t.Context(), c, func(context.Context, int, Task, io.Writer) error { return nil }); err != nil {
		t.Fatal(err)
	}
	db, err := storage.Open(c.Root, master, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err = db.Exec("UPDATE builds SET deleting=1"); err != nil {
		t.Fatal(err)
	}
	parent, err := os.OpenRoot(filepath.Join(c.Root, master))
	if err != nil {
		t.Fatal(err)
	}
	defer parent.Close()
	if err = parent.RemoveAll(c.Name); err != nil {
		t.Fatal(err)
	}
	if err = newBuild(parent, c.Name); err != nil {
		t.Fatal(err)
	}
	if err = build.ReconcileCleanup(db, parent); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = db.QueryRow("SELECT count(*) FROM historical_jobs WHERE result='built'").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err = parent.Lstat(c.Name + "/" + pendingMarker); err != nil {
		t.Fatal(err)
	}
}

func TestStopBeforeScheduling(t *testing.T) {
	for _, state := range []string{"crashed", "interrupted"} {
		t.Run(state, func(t *testing.T) {
			c := runConfig(t)
			finish, err := c.BeginPlanning()
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			cause := errors.New("cannot open staging directory")
			if state == "interrupted" {
				cause = errors.New("coordinator stopped by user")
				cancel(cause)
			}
			if err = finish(ctx, cause); err != nil {
				t.Fatal(err)
			}
			store, err := build.Open(c.Root)
			if err != nil {
				t.Fatal(err)
			}
			defer store.Close()
			h, ok := store.Execution("15amd64-default", c.Name)
			if !ok || len(h.Runs) != 1 || h.Runs[0].State != state || h.Runs[0].Reason != cause.Error() {
				t.Fatal(h)
			}
		})
	}
}

func TestRetryFailureAndSamplingWithoutJSON(t *testing.T) {
	c := runConfig(t)
	c.TrackRemaining = true
	c.ClassifyFailure, c.DisableJSON = true, true
	const master = "15amd64-default"
	g, _ := Plan([]Task{task("a")})
	_, err := g.Execute(t.Context(), c, func(ctx context.Context, id int, task Task, log io.Writer) error {
		fmt.Fprintln(log, "Checksum mismatch")
		return fmt.Errorf("%w: lost jail", ErrBuilder)
	})
	if !errors.Is(err, ErrBuilder) {
		t.Fatal(err)
	}
	dir := filepath.Join(c.Root, master, c.Name)
	if pending, err := os.ReadFile(filepath.Join(dir, ".poudriere.ports.remaining")); err != nil || string(pending) != "a ready-to-run\n" {
		t.Fatal(string(pending), err)
	}
	n, err := g.Execute(t.Context(), c, func(ctx context.Context, id int, task Task, log io.Writer) error {
		fmt.Fprintln(log, "configure: error: missing lib")
		return &PhaseFailure{Phase: "configure", Err: errors.New("dependency missing")}
	})
	if err != nil || n != 1 {
		t.Fatal(n, err)
	}
	store, err := build.Open(c.Root)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	history, ok := store.Execution(master, c.Name)
	if !ok || len(history.Runs) != 2 || history.Runs[0].State != "crashed" || !strings.Contains(history.Runs[0].Reason, "lost jail") {
		t.Fatal(history)
	}
	trends, err := store.Trends(master, "", "", "")
	if err != nil || len(trends) != 1 || trends[0].Class != "configure_error" || trends[0].Reason != "dependency missing" {
		t.Fatal(trends, err)
	}
	activity, err := store.Activity(master, c.Name)
	if err != nil || activity.Snap["now"] == "" {
		t.Fatal(activity, err)
	}
	if _, err = os.Stat(filepath.Join(dir, ".poudriere.snap_now")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if st, err := os.Stat(filepath.Join(dir, ".data.json")); err != nil || st.Size() != 0 {
		t.Fatal(st, err)
	}
}
