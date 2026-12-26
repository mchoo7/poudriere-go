package build

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func put(t *testing.T, dir, file, data string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, file), []byte(data), 0644); err != nil {
		t.Fatal(err)
	}
}

func store(t *testing.T, root string) *Store {
	t.Helper()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.Close() })
	return s
}

func link(t *testing.T, path, name string) {
	t.Helper()
	if err := os.Symlink(name, path+".new"); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(path+".new", path); err != nil {
		t.Fatal(err)
	}
}

// Mirror the hash/date, empty, missing and dangling cases in test/build_jail_json.sh.
func TestHistory(t *testing.T) {
	root := t.TempDir()
	m := filepath.Join(root, "jail-default")
	for _, name := range []string{"082d07dd3349", "ce97aa4dd1d9", "20261107_aaaaaaaaaaaa", "20261115_481479f3014c", "20261119_839b87a8368c"} {
		put(t, filepath.Join(m, name), ".data.mini.json", fmt.Sprintf(`{"buildname":%q}`, name))
	}
	put(t, filepath.Join(m, "starting"), ".data.mini.json", "")
	put(t, filepath.Join(m, "latest-per-pkg"), ".poudriere.status", "dummy")
	link(t, m+"/latest-done", "20261115_481479f3014c")
	s := store(t, root)
	for _, target := range []string{"", "missing", "starting", "20261119_839b87a8368c", "082d07dd3349"} {
		if target != "" {
			link(t, m+"/latest", target)
		}
		list, err := s.List(true)
		if err != nil || len(list) != 5 {
			t.Fatalf("%s: history %v, %v", target, list, err)
		}
		latest, err := s.List(false)
		if err != nil {
			t.Fatal(err)
		}
		if target == "" || target == "missing" || target == "starting" {
			if len(latest) != 0 {
				t.Fatalf("latest should be absent: %v", latest)
			}
		} else if len(latest) != 1 || latest[0].Name != target {
			t.Fatalf("latest %v", latest)
		}
	}
}

func TestActiveFiles(t *testing.T) {
	root := t.TempDir()
	d := root + "/m/b"
	reason := `unsupported pattern [a,b,] in bin\lib  "quoted"`
	for file, v := range map[string]string{
		"status": "parallel_build:", "ended": "45", "status.01": "build:devel/git@tiny:git-1:123:130", "status.01.journal%": "secret",
		"ports.failed":  "devel/git@tiny git-1 build compiler_error 23\n",
		"ports.ignored": "devel/example example-1 " + reason + "\n",
		"ports.skipped": "x/b b-1 git-1\nx/c c-1 b-1\nx/c c-1 git-1\n",
		"ports.built":   "x/a a-1 22\nx/d d-1 ",
		"ports.queued":  "x/a a-1 reason\nx/d d-1 reason\n",
	} {
		put(t, d, ".poudriere."+file, v)
	}
	put(t, d, ".data.mini.json", "{")
	s := store(t, root)
	b, err := s.Read("m", "b")
	if err != nil {
		t.Fatal(err)
	}
	if !b.Active() || b.Count("built") != 1 || b.Count("skipped") != 2 || b.Skipped["git-1"] != 2 {
		t.Fatal(b)
	}
	if len(b.Jobs) != 1 || b.Jobs[0].Flavor != "tiny" || b.Ports["ignored"][0].Reason != reason {
		t.Fatal(b)
	}
	if b.Ports["failed"][0].Error != "compiler_error" || len(b.Rows()) != 6 {
		t.Fatal(b.Rows())
	}
	if !slices.Equal(Chain(b.Chains(), "c-1"), []string{"c-1", "git-1"}) {
		t.Fatal(b.Chains())
	}
	if len(Chain(map[string]string{"a": "b", "b": "a"}, "a")) != 2 {
		t.Fatal("cycle")
	}
	put(t, d, ".poudriere.ports.built", "x/a a-1 22\nx/d d-1 30\n")
	put(t, d, ".poudriere.status", "stopped:done:")
	b, err = s.Read("m", "b")
	if err != nil || b.Active() || b.Count("built") != 2 || b.State() != "Failed" {
		t.Fatalf("%v %v", b, err)
	}
}

func TestCleanupAndSwitch(t *testing.T) {
	root := t.TempDir()
	for _, name := range []string{"a", "b"} {
		put(t, root+"/m/"+name, ".poudriere.status", "building:")
		put(t, root+"/m/"+name, ".poudriere.ports.built", "x/"+name+" "+name+" 15\n")
	}
	s := store(t, root)
	link(t, root+"/m/latest", "a")
	t.Run("concurrent", func(t *testing.T) {
		t.Run("writer", func(t *testing.T) {
			t.Parallel()
			for i := 0; i < 100; i++ {
				link(t, root+"/m/latest", []string{"a", "b"}[i%2])
			}
		})
		t.Run("reader", func(t *testing.T) {
			t.Parallel()
			for i := 0; i < 100; i++ {
				b, err := s.Read("m", "latest")
				if err != nil || len(b.Rows()) != 1 || b.Rows()[0].Package != b.Name {
					t.Fatalf("%v %v", b, err)
				}
			}
		})
	})
	if err := os.RemoveAll(root + "/m/b"); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Read("m", "latest"); err == nil {
		t.Fatal("deleted build returned")
	}
}

func TestArchived(t *testing.T) {
	root := t.TempDir()
	put(t, root+"/m/b", ".data.json", `{"buildname":"b","status":"stopped:done:","ports":{"built":[{"pkgname":"foo-1","origin":"devel/foo"}]}}`)
	b, err := store(t, root).Read("m", "b")
	if err != nil || !strings.Contains(fmt.Sprint(b.Rows()), "foo-1") || b.Count("built") != 1 {
		t.Fatalf("%v %v", b, err)
	}
}
