package freebsd

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"poudriere/internal/engine"
)

func TestWorkerStagesOnlyInstallDependenciesOfArchives(t *testing.T) {
	task := engine.Task{Package: "app-1", Origin: "misc/app", Deps: []string{"middle-1"}}
	g, err := engine.Plan([]engine.Task{
		task,
		{Package: "middle-1", Origin: "misc/middle", Prefix: "/usr/local", Deps: []string{"tool-1", "lib-1"}, Runtime: []string{"lib-1"}},
		{Package: "lib-1", Origin: "misc/lib"},
		{Package: "tool-1", Origin: "misc/tool"},
	})
	if err != nil {
		t.Fatal(err)
	}
	var pool Pool
	pool.UsePlan(g)
	src, dst := t.TempDir(), t.TempDir()
	if err := os.Mkdir(src+"/All", 0755); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"middle-1", "lib-1"} {
		if err := os.WriteFile(src+"/All/"+name+".pkg", []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := pool.inputPackages(src, dst, task); err != nil {
		t.Fatal(err)
	}
	if data, err := os.ReadFile(dst + "/All/lib-1.pkg"); err != nil || string(data) != "lib-1" {
		t.Fatal(string(data), err)
	}
}

func TestCarriedArchiveTimestamp(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(dir+"/All", 0755); err != nil {
		t.Fatal(err)
	}
	src := dir + "/All/foo-1.pkg"
	if err := os.WriteFile(src, []byte("pkg"), 0644); err != nil {
		t.Fatal(err)
	}
	stamp := time.Unix(1700000000, 0)
	if err := os.Chtimes(src, stamp, stamp); err != nil {
		t.Fatal(err)
	}
	dst, err := os.Create(dir + "/copy.pkg")
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if _, err := archiveDigest(dir, "foo-1", ".pkg", dst); err != nil {
		t.Fatal(err)
	}
	if st, err := dst.Stat(); err != nil || !st.ModTime().Equal(stamp) {
		t.Fatal(st, err)
	}
}

func TestIncrementalRepository(t *testing.T) {
	root := t.TempDir()
	tasks := []engine.Task{
		{Package: "a-1", Origin: "devel/a"},
		{Package: "b-1", Origin: "devel/b", Deps: []string{"a-1"}},
		{Package: "c-1", Origin: "devel/c"},
	}
	g, err := engine.Plan(tasks)
	if err != nil {
		t.Fatal(err)
	}
	r, err := openRepository(root, "first", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := openRepository(root, "locked", false); err == nil {
		t.Fatal("accepted concurrent transaction")
	}
	if _, err := r.Prepare(g, nil, false, false); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(r.dir+"/All", 0755); err != nil {
		t.Fatal(err)
	}
	done := map[string]bool{}
	for _, task := range tasks {
		if err = os.WriteFile(filepath.Join(r.dir, "All", task.Package+".pkg"), []byte(task.Origin), 0644); err != nil {
			t.Fatal(err)
		}
		done[task.Package] = true
	}
	if err = r.Publish(t.Context(), g, done); err != nil {
		t.Fatal(err)
	}
	r.Close()
	for _, test := range []struct {
		name  string
		clean bool
		force map[string]bool
		want  []string
	}{
		{"same", false, nil, nil},
		{"forced", false, map[string]bool{"devel/a": true}, []string{"a-1", "b-1"}},
		{"clean", true, nil, []string{"a-1", "c-1", "b-1"}},
		{"corrupt", false, nil, []string{"a-1", "b-1"}},
	} {
		t.Run(test.name, func(t *testing.T) {
			if test.name == "corrupt" {
				if err := os.WriteFile(root+"/.latest/All/a-1.pkg", []byte("bad"), 0644); err != nil {
					t.Fatal(err)
				}
			}
			tx, err := openRepository(root, test.name, false)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Close()
			for range 2 {
				pending, err := tx.Prepare(g, test.force, test.clean, false)
				if err != nil || !slices.Equal(pending.Packages(), test.want) {
					t.Fatal(err, pending.Packages())
				}
			}
			if latest, _ := os.Readlink(root + "/.latest"); latest != ".real_first" {
				t.Fatal("published before commit", latest)
			}
			if !test.clean {
				before, e := digest(r.dir, "c-1", io.Discard)
				if e != nil {
					t.Fatal(e)
				}
				if err := os.WriteFile(tx.dir+"/All/c-1.pkg", []byte("changed"), 0644); err != nil {
					t.Fatal(err)
				}
				after, _ := digest(r.dir, "c-1", io.Discard)
				if before != after {
					t.Fatal("modified previous generation")
				}
			}
		})
	}
}

func TestPreserveOtherPackagesAndPrune(t *testing.T) {
	root := t.TempDir()
	previous := root + "/.real_1700000000"
	if err := os.MkdirAll(previous+"/All", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(previous+"/All/imported-1.pkg", []byte("foreign"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(".real_1700000000", root+"/.latest"); err != nil {
		t.Fatal(err)
	}
	graph, err := engine.Plan([]engine.Task{{Origin: "devel/lib", Package: "lib-1"}, {Origin: "devel/app", Package: "app-1", Deps: []string{"lib-1"}}})
	if err != nil {
		t.Fatal(err)
	}
	r, err := openRepository(root, "fresh", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = r.Prepare(graph, nil, false, false); err != nil {
		t.Fatal(err)
	}
	built := map[string]bool{}
	for _, name := range graph.Packages() {
		if err = os.WriteFile(r.dir+"/All/"+name+".pkg", []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
		built[name] = true
	}
	if err = r.Publish(t.Context(), graph, built); err != nil {
		t.Fatal(err)
	}
	r.Close()
	if data, e := os.ReadFile(root + "/All/imported-1.pkg"); e != nil || string(data) != "foreign" {
		t.Fatal(e)
	}
	tx, err := openRepository(root, "clean", true)
	if err != nil {
		t.Fatal(err)
	}
	ok, err := tx.Prune(map[string]bool{"lib-1": true}, true, true, func(list []string) bool {
		slices.Sort(list)
		return slices.Equal(list, []string{"app-1.pkg", "lib-1.pkg"})
	})
	if err != nil || !ok || tx.Count() != 1 {
		t.Fatal(ok, err)
	}
	if _, err = os.Stat(root + "/All/app-1.pkg"); err != nil {
		t.Fatal("published prematurely", err)
	}
	empty, _ := engine.Plan(nil)
	if err = tx.Publish(t.Context(), empty, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = os.Stat(root + "/All/app-1.pkg"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if _, err = os.Stat(root + "/All/imported-1.pkg"); err != nil {
		t.Fatal(err)
	}
	tx.Close()
	if other, e := openRepository(root, "fresh", false); e == nil {
		other.Close()
		t.Fatal("reused previously published generation")
	}
}

func TestCopyDist(t *testing.T) {
	src, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer src.Close()
	dst, err := os.OpenRoot(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	defer dst.Close()
	if err = src.WriteFile("file", []byte("source"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = dst.WriteFile("file", []byte("cached"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = copyDist(src, dst, "file"); err != nil {
		t.Fatal(err)
	}
	if data, e := dst.ReadFile("file"); e != nil || string(data) != "cached" {
		t.Fatal(e)
	}
	if err = src.Symlink("/etc/passwd", "link"); err != nil {
		t.Fatal(err)
	}
	if err = copyDist(src, dst, "link"); err == nil {
		t.Fatal("followed distfile symlink")
	}
}

func TestJailVersionInvalidation(t *testing.T) {
	root := t.TempDir()
	g, err := engine.Plan([]engine.Task{{Origin: "devel/a", Package: "a-1", Inputs: "hash"}})
	if err != nil {
		t.Fatal(err)
	}
	first, err := openRepository(root, "first", false)
	if err != nil {
		t.Fatal(err)
	}
	first.jailVersion = "14.5-RELEASE"
	if _, err = first.Prepare(g, nil, false, false); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(first.Path()+"/All", 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(first.Path()+"/All/a-1.pkg", []byte("old"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = first.Publish(t.Context(), g, map[string]bool{"a-1": true}); err != nil {
		t.Fatal(err)
	}
	first.Close()
	for _, tc := range []struct {
		version string
		pending int
	}{{"14.5-RELEASE", 0}, {"14.5-RELEASE 1405010", 1}, {"15.1-RELEASE", 1}} {
		r, e := openRepository(root, "next", true)
		if e != nil {
			t.Fatal(e)
		}
		r.jailVersion = tc.version
		todo, e := r.Prepare(g, nil, false, true)
		r.Close()
		if e != nil || len(todo.Tasks()) != tc.pending {
			t.Fatalf("version %q, tasks %v, error %v", tc.version, todo, e)
		}
		if data, e := os.ReadFile(root + "/.buildname"); e != nil || string(data) != "first\n" {
			t.Fatal(string(data), e)
		}
	}
}

func TestChangedOptions(t *testing.T) {
	root := t.TempDir()
	task := engine.Task{Package: "a-1", Origin: "devel/a", Options: []string{"DOCS=on", "EXAMPLES=off"}}
	g, err := engine.Plan([]engine.Task{task})
	if err != nil {
		t.Fatal(err)
	}
	first, err := openRepository(root, "first", false)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = first.Prepare(g, nil, false, false); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(first.dir+"/All", 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(first.dir+"/All/a-1.pkg", []byte("a"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = first.Publish(t.Context(), g, map[string]bool{"a-1": true}); err != nil {
		t.Fatal(err)
	}
	first.Close()
	task.Options = []string{"DOCS=off", "EXAMPLES=on"}
	g, err = engine.Plan([]engine.Task{task})
	if err != nil {
		t.Fatal(err)
	}
	for _, mode := range []string{"verbose", "yes", "no"} {
		t.Run(mode, func(t *testing.T) {
			tx, err := openRepository(root, mode, true)
			if err != nil {
				t.Fatal(err)
			}
			defer tx.Close()
			tx.checkOptions, tx.VerboseOptions = mode != "no", mode == "verbose"
			var messages []string
			tx.Message = func(format string, args ...any) {
				messages = append(messages, fmt.Sprintf(format, args...))
			}
			pending, err := tx.Prepare(g, nil, false, true)
			if err != nil {
				t.Fatal(err)
			}
			want := []string{"Deleting a-1.pkg: changed options", "Pkg: +DOCS -EXAMPLES", "New: -DOCS +EXAMPLES"}
			n := map[string]int{"no": 0, "yes": 1, "verbose": 3}[mode]
			if !slices.Equal(messages, want[:n]) || len(pending.Packages()) != min(1, n) {
				t.Fatal(messages, pending.Packages())
			}
		})
	}
}

func TestInterruptedMigration(t *testing.T) {
	for _, mode := range []string{"resume", "changed-directory", "changed-package", "backup-exists"} {
		t.Run(mode, func(t *testing.T) {
			root := t.TempDir()
			task := engine.Task{Package: "a-1", Origin: "devel/a"}
			g, err := engine.Plan([]engine.Task{task})
			if err != nil {
				t.Fatal(err)
			}
			dir := root + "/.building"
			if err := os.MkdirAll(dir+"/All", 0755); err != nil {
				t.Fatal(err)
			}
			for path, contents := range map[string]string{"/.buildname": "job\n", "/All/a-1.pkg": "a"} {
				if err := os.WriteFile(dir+path, []byte(contents), 0644); err != nil {
					t.Fatal(err)
				}
			}
			r, err := openRepository(root, "job", false)
			if err != nil {
				t.Fatal(err)
			}
			r.Original = &engine.LegacyBuild{Started: 123, Results: map[string]engine.Outcome{"a-1": {Package: "a-1", Result: "built"}}}
			r.importRecords = func(_ string, records map[string]record, _ []string) error {
				rec := records[task.Package]
				rec.Task = task
				records[task.Package] = rec
				return nil
			}
			if _, err := r.Prepare(g, nil, false, false); err != nil {
				t.Fatal(err)
			}
			r.Close()
			switch mode {
			case "changed-directory":
				if err := os.Rename(dir, root+"/other"); err != nil {
					t.Fatal(err)
				}
				if err := os.Mkdir(dir, 0755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(dir+"/.buildname", []byte("job\n"), 0644); err != nil {
					t.Fatal(err)
				}
			case "changed-package":
				if err := os.WriteFile(r.dir+"/All/a-1.pkg", []byte("bad"), 0644); err != nil {
					t.Fatal(err)
				}
			case "backup-exists":
				if err := os.Mkdir(r.backupPath(), 0755); err != nil {
					t.Fatal(err)
				}
			}
			r, err = openRepository(root, "job", false)
			if err != nil {
				t.Fatal(err)
			}
			defer r.Close()
			pending, err := r.Prepare(g, nil, false, false)
			if mode != "resume" {
				if err == nil {
					t.Fatal("accepted changed state")
				}
				if _, e := os.Stat(dir); e != nil {
					t.Fatal(e)
				}
				return
			}
			if err != nil || !slices.Equal(pending.Packages(), []string{"a-1"}) {
				t.Fatal("lost imported job", err)
			}
			if err = r.Publish(t.Context(), g, map[string]bool{"a-1": true}); err != nil {
				t.Fatal(err)
			}
			if _, err := os.Lstat(dir); !os.IsNotExist(err) {
				t.Fatal("did not retire .building", err)
			}
			if s, e := os.ReadFile(root + "/.resumed_job/All/a-1.pkg"); e != nil || string(s) != "a" {
				t.Fatal(string(s), e)
			}
		})
	}
}

func TestDiscardFailedMaintenance(t *testing.T) {
	for _, fail := range []bool{false, true} {
		root := t.TempDir()
		prior := root + "/.real_prior"
		if err := os.MkdirAll(prior+"/All", 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(".real_prior", root+"/.latest"); err != nil {
			t.Fatal(err)
		}
		pkg := prior + "/All/live-1.pkg"
		if err := os.WriteFile(pkg, []byte("live"), 0644); err != nil {
			t.Fatal(err)
		}
		r, err := openRepository(root, "repo-1", true)
		if err != nil {
			t.Fatal(err)
		}
		ok, err := r.Prune(nil, true, false, func([]string) bool {
			if fail {
				if err := os.Remove(pkg); err != nil {
					t.Fatal(err)
				}
			}
			return true
		})
		if ok == fail || (err != nil) != fail {
			t.Fatal(ok, err)
		}
		if err := r.Close(); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(r.dir); !os.IsNotExist(err) {
			t.Fatal("unpublished stage remains", err)
		}
		if _, err := os.Stat(root + "/.latest"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestPkgcleanPendingBuild(t *testing.T) {
	root := t.TempDir()
	for dir, pkg := range map[string]string{".real_live": "published-1.pkg", ".building": "staged-1.pkg"} {
		if err := os.MkdirAll(root+"/"+dir+"/All", 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(root+"/"+dir+"/All/"+pkg, []byte(pkg), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(".real_live", root+"/.latest"); err != nil {
		t.Fatal(err)
	}
	r, err := openRepository(root, "clean-1", true)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	ok, err := r.Prune(nil, false, false, func(list []string) bool { return slices.Equal(list, []string{"staged-1.pkg"}) })
	if !ok || err != nil || !r.CleaningBuild() {
		t.Fatal(ok, err)
	}
	if err = r.CommitCleanup(); err != nil {
		t.Fatal(err)
	}
	if items, err := os.ReadDir(root + "/.building/All"); err != nil || len(items) != 0 {
		t.Fatal(items, err)
	}
	if _, err = os.Stat(root + "/.latest/All/published-1.pkg"); err != nil {
		t.Fatal(err)
	}
}

func TestNewNameSeedsFromShellBuild(t *testing.T) {
	for _, clean := range []bool{false, true} {
		root := t.TempDir()
		dir := root + "/.building"
		if err := os.MkdirAll(dir+"/All", 0755); err != nil {
			t.Fatal(err)
		}
		for path, data := range map[string]string{"/.buildname": "old\n", "/All/pkg-1.pkg": "package"} {
			if err := os.WriteFile(dir+path, []byte(data), 0644); err != nil {
				t.Fatal(err)
			}
		}
		task := engine.Task{Package: "pkg-1", Origin: "misc/pkg"}
		g, err := engine.Plan([]engine.Task{task})
		if err != nil {
			t.Fatal(err)
		}
		r, err := openRepository(root, "new", false)
		if err != nil {
			t.Fatal(err)
		}
		defer r.Close()
		r.importRecords = func(_ string, records map[string]record, _ []string) error {
			rec := records["pkg-1"]
			rec.Task = task
			records["pkg-1"] = rec
			return nil
		}
		pending, err := r.Prepare(g, nil, clean, false)
		if err != nil || (len(pending.Packages()) > 0) != clean {
			t.Fatal(pending, err)
		}
		if !clean {
			if err = r.Publish(t.Context(), g, nil); err != nil {
				t.Fatal(err)
			}
			if _, err = os.Stat(root + "/.latest/All/pkg-1.pkg"); err != nil {
				t.Fatal(err)
			}
			if _, err = os.Stat(dir); !os.IsNotExist(err) {
				t.Fatal("stale shell stage", err)
			}
		}
	}
}

func TestCorruptSubpackageCancelsWholeReuseGroup(t *testing.T) {
	src := t.TempDir()
	if err := os.Mkdir(filepath.Join(src, "All"), 0755); err != nil {
		t.Fatal(err)
	}
	task := engine.Task{Package: "lib", Origin: "devel/lib", Subpackages: map[string]string{"docs": "lib-docs"}}
	repo := Repository{dir: t.TempDir(), previous: map[string]record{}, current: map[string]record{}}
	for _, name := range task.Archives() {
		if err := os.WriteFile(filepath.Join(src, "All", name+".pkg"), []byte(name), 0644); err != nil {
			t.Fatal(err)
		}
		sum, err := digest(src, name, io.Discard)
		if err != nil {
			t.Fatal(err)
		}
		v := task
		v.Package = name
		repo.previous[name] = record{Task: v, Digest: sum}
	}
	if err := os.WriteFile(filepath.Join(src, "All/lib-docs.pkg"), []byte("broken"), 0644); err != nil {
		t.Fatal(err)
	}
	for _, dry := range []bool{true, false} {
		if ok, err := repo.stageGroup(src, task, dry); err != nil || ok || len(repo.current) > 0 {
			t.Fatal(ok, err, repo.current)
		}
		if _, err := os.Stat(filepath.Join(repo.dir, "All/lib.pkg")); !os.IsNotExist(err) {
			t.Fatalf("partial group survived, stat returned %v", err)
		}
	}
}
