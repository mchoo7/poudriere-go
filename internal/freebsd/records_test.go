package freebsd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"poudriere/internal/build"
	"poudriere/internal/config"
	"poudriere/internal/engine"
	"poudriere/internal/storage"
	"poudriere/internal/testutil"
)

func TestRepositoryRecoveryAcrossSwitch(t *testing.T) {
	root := t.TempDir()
	l := &Layout{Packages: root, Settings: config.Settings{Data: t.TempDir()}}
	p := Pool{layout: l, Selectors: config.Options{Jail: "j", Tree: "t"}}
	r, err := p.Repository(t.Context(), "build", false)
	if err != nil {
		t.Fatal(err)
	}
	db, err := r.database()
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("b", 32)
	session, _, err := db.Start(storage.Plan{Name: "build", Token: key, Workers: 1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	rec := record{Task: engine.Task{Package: "a", Origin: "devel/a", Deps: []string{"c", "b"}, Runtime: []string{"b"}, Inputs: "key", Options: []string{"TEST=on", "OTHER=off"}, Subpackages: map[string]string{"docs": "a-docs"}},
		ABI: "FreeBSD:15:amd64", Flavor: "standard", Digest: "digest", Versionless: true, Libraries: &libraryInfo{Provides: []string{"foo"}, Requires: []string{"bar", "baz"}}}
	r.current["a"] = rec
	if err = r.save(r.state); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(r.state)
	if err != nil || len(data) > 100 {
		t.Fatal(len(data), err)
	}
	staged, err := r.load(data, true)
	if err != nil || !reflect.DeepEqual(staged.Records["a"], rec) {
		t.Fatal(staged, err)
	}
	if err = session.Transition("publishing", "committing:", 0); err != nil {
		t.Fatal(err)
	}
	if err = r.save(filepath.Join(root, ".records_build")); err != nil {
		t.Fatal(err)
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	if ok, err := p.RecoverPublication("build", key); err != nil || ok {
		t.Fatal("not yet switched", ok, err)
	}
	if err = os.Symlink(".real_build", root+"/.latest"); err != nil {
		t.Fatal(err)
	}
	if ok, err := p.RecoverPublication("build", "other"); err != nil || ok {
		t.Fatal("wrong build", ok, err)
	}
	if ok, err := p.RecoverPublication("build", key); err != nil || !ok {
		t.Fatal("switched", ok, err)
	}
	if _, err = p.Repository(t.Context(), "build", false); err == nil {
		t.Fatal("accepted published generation")
	}
	check, err := storage.Open(filepath.Join(l.Settings.Data, "logs", "bulk"), "j-t", false)
	if err != nil {
		t.Fatal(err)
	}
	defer check.Close()
	var n int
	if err = check.QueryRow("SELECT count(*) FROM repository_generations WHERE state='published' AND build_token=?", key).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err = check.QueryRow("SELECT count(*) FROM packages").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
}

func TestKillRepositorySwitch(t *testing.T) {
	pool := func(root string) *Pool {
		return &Pool{layout: &Layout{Packages: root + "/packages", Settings: config.Settings{Data: root + "/data"}}, Selectors: config.Options{Jail: "j", Tree: "t"}}
	}
	key := strings.Repeat("e", 32)
	root := testutil.Crash(t, func(root string, kill func()) {
		p := pool(root)
		if err := os.Mkdir(root+"/data", 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(root+"/packages", 0755); err != nil {
			t.Fatal(err)
		}
		r, err := p.Repository(t.Context(), "build", false)
		if err != nil {
			t.Fatal(err)
		}
		db, err := r.database()
		if err != nil {
			t.Fatal(err)
		}
		run, _, err := db.Start(storage.Plan{Name: "build", Token: key, Workers: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = run.Transition("publishing", "committing:", 0); err != nil {
			t.Fatal(err)
		}
		g, err := engine.Plan(nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = r.publish(t.Context(), g, nil); err != nil {
			t.Fatal(err)
		}
		// .latest has changed, but published() has not run.
		kill()
	})
	p := pool(root)
	if link, err := os.Readlink(root + "/packages/.latest"); err != nil || link != ".real_build" {
		t.Fatal(link, err)
	}
	ok, err := p.RecoverPublication("build", key)
	if err != nil || !ok {
		t.Fatal(ok, err)
	}
	db, err := storage.Open(root+"/data/logs/bulk", "j-t", true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if status, _, err := db.Recover("build", key, ok); err != nil || status != "stopped:done:" {
		t.Fatal(status, err)
	}
}

func TestKillRepositoryPreparation(t *testing.T) {
	root := testutil.Crash(t, func(root string, kill func()) {
		r, err := openRepository(root, "one", false)
		if err != nil {
			t.Fatal(err)
		}
		if err = os.WriteFile(filepath.Join(r.dir, "partial"), []byte("unfinished"), 0644); err != nil {
			t.Fatal(err)
		}
		kill()
	})
	r, err := openRepository(root, "one", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(filepath.Join(r.dir, "partial")); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(r.dir, preparing), []byte(strings.Repeat("0", 32)), 0600); err != nil {
		t.Fatal(err)
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	if r, err = openRepository(root, "one", false); err == nil {
		r.Close()
		t.Fatal("accepted unrelated staging directory")
	}
}

func TestDiscardOutput(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(dir+"/All", 0755); err != nil {
		t.Fatal(err)
	}
	r := Repository{dir: dir}
	task := engine.Task{Package: "a-1", Subpackages: map[string]string{"docs": "a-docs-1"}}
	for _, name := range []string{"a-1", "a-docs-1", "other-1"} {
		if err := os.WriteFile(dir+"/All/"+name+".pkg", []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.DiscardOutput(task, []string{"a-1", "other-1"}); err == nil {
		t.Fatal("allowed unrelated archive")
	}
	if _, err := os.Stat(dir + "/All/a-1.pkg"); err != nil {
		t.Fatal(err)
	}
	if err := r.DiscardOutput(task, task.Archives()); err != nil {
		t.Fatal(err)
	}
	if files, err := os.ReadDir(dir + "/All"); err != nil || len(files) != 1 || files[0].Name() != "other-1.pkg" {
		t.Fatal(files, err)
	}
}

func TestReusedArchiveBoundToBuild(t *testing.T) {
	root := t.TempDir()
	r, err := openRepository(root, "one", false)
	if err != nil {
		t.Fatal(err)
	}
	task := engine.Task{Package: "port-1.0", Origin: "misc/port", Options: []string{"DOCS=on"}}
	r.current[task.Package] = record{Task: task, Digest: "verified", ABI: "FreeBSD:15:*", Libraries: &libraryInfo{}}
	if err = r.save(r.state); err != nil {
		t.Fatal(err)
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	r, err = openRepository(root, "one", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	data, err := os.ReadFile(r.state)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.load(data, true); err != nil {
		t.Fatal(err)
	}
	db, err := r.database()
	if err != nil {
		t.Fatal(err)
	}
	key := strings.Repeat("c", 32)
	p := storage.Plan{Name: "one", Token: key, Workers: 1, StagedToken: r.stagedToken, Resolved: []storage.Job{{Producer: task.Package, Package: task.Package, Origin: task.Origin, Action: "reused", Options: task.Options}}}
	preview := p
	preview.Dry, preview.StagedToken = true, ""
	run, _, err := db.Start(preview, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := run.Transition("dry_run", "stopped:done:", 100); err != nil {
		t.Fatal(err)
	}
	p.Existing = true
	if _, _, err = db.Start(p, nil); err != nil {
		t.Fatal(err)
	}
	var digest, token string
	if err = db.QueryRow(`SELECT a.digest,g.build_token FROM resolved_archives p JOIN artifacts a ON a.id=p.artifact_id JOIN repository_generations g ON g.token=?`, r.stagedToken).Scan(&digest, &token); err != nil || digest != "verified" || token != key {
		t.Fatal(digest, token, err)
	}
	if _, err = db.Exec("DELETE FROM repository_generations"); err != nil {
		t.Fatal(err)
	}
	var abi string
	if err = db.QueryRow("SELECT a.digest,p.abi FROM resolved_archives p JOIN artifacts a ON a.id=p.artifact_id").Scan(&digest, &abi); err != nil || digest != "verified" || abi != "FreeBSD:15:*" {
		t.Fatal(digest, abi, err)
	}
	if _, err = db.Exec("DELETE FROM builds"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = db.QueryRow("SELECT count(*) FROM artifacts").Scan(&n); err != nil || n != 0 {
		t.Fatal("retained a discarded plan's last artifact", n, err)
	}
}

func TestJobMetadataBeforePublication(t *testing.T) {
	data := t.TempDir()
	l := &Layout{Packages: t.TempDir(), Settings: config.Settings{Data: data}}
	p := Pool{layout: l, Selectors: config.Options{Jail: "j", Tree: "t"}}
	r, err := p.Repository(t.Context(), "build", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if err = r.save(r.state); err != nil {
		t.Fatal(err)
	}
	db, err := r.database()
	if err != nil {
		t.Fatal(err)
	}
	task := engine.Task{Package: "a-1", Origin: "devel/a", Inputs: "inputs", Options: []string{"DOCS=on"}, Runtime: []string{"b-1"}, Deps: []string{"b-1", "tool-2"}}
	full, err := engine.Plan([]engine.Task{task, {Package: "b-1", Origin: "devel/b"}, {Package: "tool-2", Origin: "devel/tool"}})
	if err != nil {
		t.Fatal(err)
	}
	g, err := full.Pending(func(t engine.Task) bool { return t.Package != "a-1" })
	if err != nil {
		t.Fatal(err)
	}
	c := engine.Run{Root: filepath.Join(data, "logs", "bulk"), Jail: "j", Tree: "t", Name: "build", Workers: 1, FullPlan: full, Repository: engine.Repository{Verify: r.Archives}}
	r.Describe(full, g, &c)
	var id int64
	c.Repository.Publish = func(ctx context.Context, built map[string]bool) error {
		var abi, dep, opt, lib string
		err := db.QueryRow(`SELECT o.package_id,p.abi,d.dependency,v.value,l.name FROM job_outputs o
 JOIN packages p ON p.id=o.package_id JOIN package_dependencies d ON d.package_id=p.id
 JOIN package_options v ON v.package_id=p.id JOIN package_libraries l ON l.package_id=p.id
 WHERE d.kind='build' AND d.ordinal=1 AND l.kind='requires'`).Scan(&id, &abi, &dep, &opt, &lib)
		if err != nil || abi != "FreeBSD:15:amd64" || dep != "tool-2" || opt != "DOCS=on" || lib != "libb.so" {
			t.Fatalf("job metadata %v %v %v %v %v", err, abi, dep, opt, lib)
		}
		var count int
		if err = db.QueryRow("SELECT count(*) FROM generation_packages").Scan(&count); err != nil || count != 0 {
			t.Fatal("unpublished output in reuse inventory", count, err)
		}
		return r.Publish(ctx, full, built)
	}
	_, err = g.Execute(t.Context(), c, func(_ context.Context, _ int, t engine.Task, _ io.Writer) error {
		r.manifests.Store(t.Package, manifest{ABI: "FreeBSD:15:amd64", libraryInfo: libraryInfo{Requires: []string{"libb.so"}}})
		if err := os.MkdirAll(filepath.Join(r.dir, "All"), 0755); err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(r.dir, "All", t.Package+".pkg"), []byte("verified"), 0644)
	})
	if err != nil {
		t.Fatal(err)
	}
	var linked int64
	if err = db.QueryRow("SELECT package_id FROM generation_packages WHERE pkgname='a-1'").Scan(&linked); err != nil || id == 0 || linked != id {
		t.Fatal(id, linked, err)
	}
	if _, err = db.Exec("DELETE FROM builds"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err = db.QueryRow("SELECT count(*) FROM package_libraries").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err = db.Exec("DELETE FROM repository_generations"); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow("SELECT count(*) FROM packages").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	if err = db.QueryRow("SELECT count(*) FROM artifacts").Scan(&n); err != nil || n != 0 {
		t.Fatal("retained a discarded generation's last artifact", n, err)
	}
}

func TestRebuildReasonWithReusedDependency(t *testing.T) {
	lib := engine.Task{Origin: "devel/lib", Package: "lib-2"}
	app := engine.Task{Origin: "misc/app", Package: "app-1", Prefix: "/usr/local", Runtime: []string{lib.Package}, Deps: []string{lib.Package}}
	full, err := engine.Plan([]engine.Task{lib, app})
	if err != nil {
		t.Fatal(err)
	}
	previous := app
	previous.Deps, previous.Runtime = []string{"lib-1"}, []string{"lib-1"}
	r := &Repository{CheckDeps: true, previous: map[string]record{app.Package: {Task: previous, Digest: "verified"}}, current: map[string]record{lib.Package: {Task: lib}}}
	pending, err := full.Incremental(func(t engine.Task) bool {
		return t.Package == lib.Package || r.reusable(r.previous[t.Package], t)
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	var run engine.Run
	r.Describe(full, pending, &run)
	reason := run.Repository.RebuildReason[app.Package]
	if !run.Repository.Reused[lib.Package] || !strings.Contains(reason, "lib-1") || !strings.Contains(reason, "lib-2") {
		t.Fatalf("expected replaced runtime dependency in rebuild reason, got %q", reason)
	}
}

func TestStagedReuseSurvivesResume(t *testing.T) {
	root := t.TempDir()
	tool := engine.Task{Package: "tool-1", Origin: "devel/tool", RequiredBy: "misc/app"}
	app := engine.Task{Package: "app-1", Origin: "misc/app", Prefix: "/usr/local", Deps: []string{tool.Package}}
	first, err := openRepository(root, "first", false)
	if err != nil {
		t.Fatal(err)
	}
	g, err := engine.Plan([]engine.Task{tool, app})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = first.Prepare(g, nil, false, false); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(first.dir+"/All", 0755); err != nil {
		t.Fatal(err)
	}
	done := map[string]bool{}
	for _, pkg := range g.Packages() {
		done[pkg] = true
		if err = os.WriteFile(first.dir+"/All/"+pkg+".pkg", []byte(pkg), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err = first.Publish(t.Context(), g, done); err != nil {
		t.Fatal(err)
	}
	first.Close()

	t.Run("dry run distinguishes trimmed tools from reused packages", func(t *testing.T) {
		changed := tool
		changed.Inputs = "changed"
		full, err := engine.Plan([]engine.Task{changed, app})
		if err != nil {
			t.Fatal(err)
		}
		r, err := openRepository(root, "preview", true)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		r.trim = true
		pending, err := r.Prepare(full, nil, false, true)
		if err != nil || len(pending.Packages()) != 0 {
			t.Fatal(pending, err)
		}
		run := engine.Run{Root: t.TempDir(), Jail: "j", Tree: "t", Name: "preview", Workers: 1, FullPlan: full, RunOptions: engine.RunOptions{Dry: true}}
		r.Describe(full, pending, &run)
		if _, err = pending.Execute(t.Context(), run, func(context.Context, int, engine.Task, io.Writer) error {
			t.Fatal("worker started during a dry run")
			return nil
		}); err != nil {
			t.Fatal(err)
		}
		s, err := build.Open(run.Root)
		if err != nil {
			t.Fatal(err)
		}
		defer s.Close()
		if summary, ok := s.Execution("j-t", "preview"); !ok || summary.Reused != 1 {
			t.Fatalf("expected only the app to be reused, got %+v", summary)
		}
		if ports, total, ok := s.PlanPage("j-t", "preview", "trimmed", "", 1, 25); !ok || total != 1 || len(ports) != 1 || ports[0].Package != tool.Package {
			t.Fatalf("expected the changed tool to be trimmed, got %+v", ports)
		}
	})

	// A change in build-only tools and bulk -t both permit reuse.
	tool.Package, app.Deps, app.Test = "tool-2", []string{"tool-2"}, true
	g, err = engine.Plan([]engine.Task{tool, app})
	if err != nil {
		t.Fatal(err)
	}
	open := func() *Repository {
		t.Helper()
		r, err := openRepository(root, "next", false)
		if err != nil {
			t.Fatal(err)
		}
		r.trim = true
		return r
	}
	for range 2 {
		r := open()
		pending, err := r.Prepare(g, nil, false, false)
		if err != nil || len(pending.Packages()) != 0 || r.current["app-1"].Digest == "" {
			t.Fatal("lost staged reuse", pending, err)
		}
		r.Close()
	}
	r := open()
	defer r.Close()
	if _, err = r.Prepare(g, nil, false, false); err != nil {
		t.Fatal(err)
	}
	path := r.dir + "/All/app-1.pkg"
	if err = os.WriteFile(path, []byte("changed"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = r.Publish(t.Context(), g, nil); err == nil || !strings.Contains(err.Error(), "staged package changed") {
		t.Fatal("published changed archive", err)
	}
	if _, err = r.Prepare(g, nil, false, false); err == nil {
		t.Fatal("accepted changed archive on resume")
	}
	if err = os.WriteFile(path, []byte("app-1"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(r.dir+"/All/orphan-1.pkg", []byte("unverified"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = r.Publish(t.Context(), g, nil); err == nil || !strings.Contains(err.Error(), "unexpected staged package") {
		t.Fatal("published unrelated archive", err)
	}
	if got, err := os.Readlink(root + "/.latest"); err != nil || got != ".real_first" {
		t.Fatal(got, err)
	}
}

func TestRejectChangedOutputBeforeFlatInstall(t *testing.T) {
	data := t.TempDir()
	l := &Layout{Packages: t.TempDir(), Settings: config.Settings{Data: data, FlatRepo: true}}
	p := Pool{layout: l, Selectors: config.Options{Jail: "j", Tree: "t"}}
	r, err := p.Repository(t.Context(), "new", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	g, err := engine.Plan([]engine.Task{{Package: "a-1", Origin: "cat/a"}})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Prepare(g, nil, true, false); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{r.root, r.dir} {
		if err = os.Mkdir(dir+"/All", 0755); err != nil {
			t.Fatal(err)
		}
	}
	const path = "/All/a-1.pkg"
	if err = os.WriteFile(r.root+path, []byte("live"), 0644); err != nil {
		t.Fatal(err)
	}
	c := engine.Run{Root: filepath.Join(data, "logs", "bulk"), Jail: "j", Tree: "t", Name: "new", Workers: 1, FullPlan: g, Repository: engine.Repository{Verify: r.Archives}}
	r.Describe(g, g, &c)
	c.Repository.Publish = func(ctx context.Context, built map[string]bool) error {
		if err := os.WriteFile(r.dir+path, []byte("changed"), 0644); err != nil {
			return err
		}
		return r.Publish(ctx, g, built)
	}
	_, err = g.Execute(t.Context(), c, func(context.Context, int, engine.Task, io.Writer) error {
		return os.WriteFile(r.dir+path, []byte("committed"), 0644)
	})
	if err == nil || !strings.Contains(err.Error(), "staged package changed") {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(r.root + path); err != nil || string(got) != "live" {
		t.Fatal("live package overwritten", string(got), err)
	}
}

func TestReuseNativeStageAcrossNames(t *testing.T) {
	root, logs := t.TempDir(), t.TempDir()
	g, err := engine.Plan([]engine.Task{{Package: "a-1", Origin: "devel/a", Inputs: "same"}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := repositoryAt(root, "first", false, logs, "j-t")
	if err != nil {
		t.Fatal(err)
	}
	pending, err := r.Prepare(g, nil, false, false)
	if err != nil {
		t.Fatal(err)
	}
	run := engine.Run{Root: logs, Jail: "j", Tree: "t", Name: "first", Workers: 1, FullPlan: g, RunOptions: engine.RunOptions{NoCommit: true}, Repository: engine.Repository{Verify: r.Archives}}
	r.Describe(g, pending, &run)
	_, err = pending.Execute(t.Context(), run, func(context.Context, int, engine.Task, io.Writer) error {
		if err := os.MkdirAll(r.dir+"/All", 0755); err != nil {
			return err
		}
		return os.WriteFile(r.dir+"/All/a-1.pkg", []byte("committed"), 0644)
	})
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(r.dir+"/All/uncommitted-1.pkg", []byte("unverified"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = r.Close(); err != nil {
		t.Fatal(err)
	}
	next, err := repositoryAt(root, "second", false, logs, "j-t")
	if err != nil {
		t.Fatal(err)
	}
	defer next.Close()
	pending, err = next.Prepare(g, nil, false, false)
	if err != nil || len(pending.Packages()) != 0 {
		t.Fatal(pending, err)
	}
	files, err := os.ReadDir(next.dir + "/All")
	if err != nil || len(files) != 1 || files[0].Name() != "a-1.pkg" {
		t.Fatal(files, err)
	}
}

func TestKillMaintenance(t *testing.T) {
	root := testutil.Crash(t, func(root string, kill func()) {
		if err := os.Mkdir(root+"/All", 0755); err != nil {
			t.Fatal(err)
		}
		r, err := openRepository(root, "repo-aborted", true)
		if err != nil {
			t.Fatal(err)
		}
		if ok, err := r.Reindex(); !ok || err != nil {
			t.Fatal(err)
		}
		kill()
	})
	if err := os.Mkdir(root+"/.real_repo-unrelated", 0755); err != nil {
		t.Fatal(err)
	}
	r, err := openRepository(root, "retry", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	if _, err = os.Stat(root + "/.real_repo-aborted"); !os.IsNotExist(err) {
		t.Fatal("leaked maintenance stage", err)
	}
	if _, err = os.Stat(root + "/.real_repo-unrelated"); err != nil {
		t.Fatal(err)
	}
}
