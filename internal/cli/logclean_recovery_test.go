package cli

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"poudriere/internal/build"
	"poudriere/internal/engine"
	"poudriere/internal/storage"
	"poudriere/internal/testutil"
)

func TestKillPartialLogclean(t *testing.T) {
	const master = "j-default"
	work := testutil.Crash(t, func(work string, kill func()) {
		fixture(t, work, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+work)
		root := filepath.Join(work, "data/logs/bulk")
		c := engine.Run{Root: root, Jail: "j", Tree: "default", Name: "test", Workers: 1}
		g, err := engine.Plan([]engine.Task{{Package: "app-1", Origin: "cat/app"}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err = g.Execute(t.Context(), c, func(context.Context, int, engine.Task, io.Writer) error { return nil }); err != nil {
			t.Fatal(err)
		}
		s, err := build.Open(root)
		if err != nil {
			t.Fatal(err)
		}
		err = s.RemoveBuild(master, c.Name, func(path string) error {
			if !strings.HasPrefix(path, ".logclean-") {
				t.Fatal(path)
			}
			if err := os.Remove(filepath.Join(root, master, path, storage.Marker)); err != nil {
				t.Fatal(err)
			}
			kill()
			return nil
		})
		t.Fatal(err)
	})
	root := filepath.Join(work, "data/logs/bulk")
	s, err := build.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if list, err := s.History(master); err != nil || len(list) != 0 {
		t.Fatal("partial directory visible", list, err)
	}
	runFixture(t, work, "logclean", "-n", "-a")
	if list, err := s.PendingCleanup(); err != nil || len(list) != 1 {
		t.Fatal("dry run changed state", list, err)
	}
	// A different directory in the hidden location must be left alone.
	paths, err := filepath.Glob(filepath.Join(root, master, ".logclean-*"))
	if err != nil || len(paths) != 1 {
		t.Fatal(paths, err)
	}
	tmp := paths[0]
	if err = os.Rename(tmp, tmp+".original"); err != nil {
		t.Fatal(err)
	}
	fixture(t, tmp, "other", "untouched")
	if err = recoverLogCleanup(root, master); err == nil {
		t.Fatal("accepted replacement directory")
	}
	if err = os.Remove(filepath.Join(tmp, "other")); err != nil {
		t.Fatal(err)
	}
	if err = os.Remove(tmp); err != nil {
		t.Fatal(err)
	}
	if err = os.Rename(tmp+".original", tmp); err != nil {
		t.Fatal(err)
	}
	runFixture(t, work, "logclean", "-y", "-a")
	if list, err := s.PendingCleanup(); err != nil || len(list) != 0 {
		t.Fatal(list, err)
	}
	if _, err := os.Lstat(tmp); !os.IsNotExist(err) {
		t.Fatal("leftover directory", err)
	}
	for _, name := range []string{"latest", "latest-done"} {
		if _, err := os.Lstat(filepath.Join(root, master, name)); !os.IsNotExist(err) {
			t.Fatal("stale alias", name, err)
		}
	}
	if trends, err := s.Trends(master, "", "", ""); err != nil || len(trends) != 1 || trends[0].CurrentFile != "" {
		t.Fatal(trends, err)
	}
}
