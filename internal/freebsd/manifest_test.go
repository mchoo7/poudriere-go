package freebsd

import (
	"os"
	"path/filepath"
	"slices"
	"testing"

	"poudriere/internal/engine"
)

func TestAdoptManifest(t *testing.T) {
	task := engine.Task{Package: "a-1", Origin: "cat/a@small", Prefix: "/usr/local", Inputs: "plan", Subpackages: map[string]string{"tools": "a-tools-1"}, Options: []string{"DOCS=off"}, Runtime: []string{"lib-1"}}
	for _, tc := range []string{"match", "wrongABI", "missing", "options", "prefix", "flavor", "runtime", "unchecked"} {
		t.Run(tc, func(t *testing.T) {
			r := Repository{abi: "FreeBSD:14:amd64", checkOptions: true, CheckDeps: true, previous: map[string]record{}}
			for _, pkg := range task.Archives() {
				rec := record{Task: engine.Task{Package: pkg, Origin: "cat/a", Prefix: task.Prefix, Options: task.Options}, ABI: "FreeBSD:14:*", Digest: "verified", Flavor: "small"}
				if pkg != "a-1" {
					rec.Task.Runtime = []string{"a-1", "lib-1"}
					switch tc {
					case "wrongABI":
						rec.ABI = "FreeBSD:13:amd64"
					case "missing":
						continue
					case "options":
						rec.Task.Options = []string{"DOCS=on"}
					case "flavor":
						rec.Flavor = "large"
					case "prefix":
						rec.Task.Prefix = "/other"
					case "runtime":
						rec.Task.Runtime = []string{"lib-2"}
					case "unchecked":
						rec.Task.Options = nil
						rec.Task.Runtime = nil
						r.CheckDeps = false
						r.checkOptions = false
					}
				}
				r.previous[pkg] = rec
			}
			r.adopt(task)
			if got, want := engine.SameTask(task, r.previous[task.Package].Task), tc == "match" || tc == "unchecked"; got != want {
				t.Errorf("reused=%t, want %t", got, want)
			}
		})
	}
}

func TestRepositoryTransition(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(root+"/All", 0755); err != nil {
		t.Fatal(err)
	}
	for _, file := range []string{"All/a-1.txz", "All/b-1.pkg", "README", "data.pkg"} {
		if err := os.WriteFile(root+"/"+file, []byte(file), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("data.pkg", root+"/data.tzst"); err != nil {
		t.Fatal(err)
	}
	g, _ := engine.Plan(nil)
	for i, mode := range []string{"atomic", "flat"} {
		r, err := openRepository(root, mode, true)
		if err != nil {
			t.Fatal(err)
		}
		r.flat = i == 1
		ok, err := r.Prune(nil, true, false, func([]string) bool { return true })
		if err != nil || !ok {
			t.Fatalf("stage: %t, %v", ok, err)
		}
		if err = r.Publish(t.Context(), g, nil); err != nil {
			t.Fatal(err)
		}
		r.Close()
		if st, err := os.Lstat(root + "/All"); err != nil || st.IsDir() != r.flat {
			t.Fatal(mode, st, err)
		}
		if data, err := os.ReadFile(root + "/All/a-1.pkg"); err != nil || string(data) != "All/a-1.txz" {
			t.Fatal(string(data), err)
		}
		if data, err := os.ReadFile(root + "/README"); err != nil || string(data) != "README" {
			t.Fatal(string(data), err)
		}
	}
	files, _ := filepath.Glob(root + "/.real_import-*/All/a-1.txz")
	if len(files) != 1 {
		t.Fatalf("expected original package, found %v", files)
	}
}

func TestFootprintRestoredTimestamp(t *testing.T) {
	root := t.TempDir()
	path := root + "/test"
	if err := os.WriteFile(path, []byte("000"), 0644); err != nil {
		t.Fatal(err)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	l := Layout{workerRoot: root}
	before, err := l.footprint(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(path, []byte("111"), 0644); err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(path, st.ModTime(), st.ModTime()); err != nil {
		t.Fatal(err)
	}
	after, err := l.footprint(t.Context())
	if err != nil || before["test"] == after["test"] {
		t.Fatal("changed contents went undetected", err)
	}
}

func TestDeleteUnqueued(t *testing.T) {
	root := t.TempDir()
	if err := os.Mkdir(root+"/All", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root+"/All/unrelated-1.pkg", []byte("original"), 0644); err != nil {
		t.Fatal(err)
	}
	r, err := openRepository(root, "next", false)
	if err != nil {
		t.Fatal(err)
	}
	defer r.Close()
	r.DeleteUnqueued = true
	g, _ := engine.Plan([]engine.Task{{Package: "a-1", Origin: "cat/a"}})
	pending, err := r.Prepare(g, nil, false, false)
	if err != nil || !slices.Equal(pending.Packages(), []string{"a-1"}) || r.Count() != 0 {
		t.Fatal("unexpected plan", err)
	}
	if _, err = os.Stat(root + "/All/unrelated-1.pkg"); err != nil {
		t.Fatal(err)
	}
}
