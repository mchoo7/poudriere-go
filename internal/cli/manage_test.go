package cli

import (
	"os"
	"path/filepath"
	"testing"

	"poudriere/internal/config"
)

func TestNullJailRequiresMountpoint(t *testing.T) {
	etc, base := t.TempDir(), t.TempDir()
	if err := os.WriteFile(etc+"/poudriere.conf", []byte("NO_ZFS=yes\nBASEFS="+base+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	args := []string{"-c", "-j", "current", "-a", "amd64", "-m", "null", "-S", "/usr/src"}
	path := filepath.Join(base, "jails", "current")
	check := func(args []string) {
		t.Helper()
		code, err := manage(t.Context(), config.Options{Etc: etc}, "jail", args, false)
		if err != nil || code != 64 {
			t.Fatalf("missing -M: status %d, error %v", code, err)
		}
		if _, err := os.Lstat(etc + "/poudriere.d/jails"); !os.IsNotExist(err) {
			t.Errorf("invalid import created a registry: %v", err)
		}
	}
	check(args)
	if _, err := os.Lstat(path); !os.IsNotExist(err) {
		t.Fatal("invalid import created a jail root", err)
	}
	// A supplied version must not turn an existing directory into an
	// implicit import or cause its contents to be removed.
	if err := os.MkdirAll(path+"/usr/bin", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path+"/usr/bin/make", []byte("existing"), 0644); err != nil {
		t.Fatal(err)
	}
	check(append(args, "-v", "15.1"))
	if b, err := os.ReadFile(path + "/usr/bin/make"); err != nil || string(b) != "existing" {
		t.Fatal("existing jail changed", err)
	}
}

func TestRollbackThroughSymlinkedParent(t *testing.T) {
	base, other := t.TempDir(), t.TempDir()
	alias := filepath.Join(t.TempDir(), "jails")
	if err := os.Symlink(base, alias); err != nil {
		t.Fatal(err)
	}
	tree := managedTree{jail: true}
	if err := tree.create(t.Context(), alias+"/current", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(alias+"/current/partial", nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(other+"/current", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(alias); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(other, alias); err != nil {
		t.Fatal(err)
	}
	if err := tree.remove(t.Context()); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(base + "/current"); !os.IsNotExist(err) {
		t.Errorf("partial install remains: %v", err)
	}
	if _, err := os.Stat(other + "/current"); err != nil {
		t.Errorf("unrelated directory removed: %v", err)
	}
}

func TestRollbackRefusesReplacement(t *testing.T) {
	tree := managedTree{jail: true}
	if err := tree.create(t.Context(), t.TempDir()+"/current", ""); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tree.path, tree.path+".old"); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(tree.path, 0755); err != nil {
		t.Fatal(err)
	}
	if err := tree.remove(t.Context()); err == nil {
		t.Fatal("expected rollback to reject replacement directory")
	}
	if _, err := os.Stat(tree.path); err != nil {
		t.Fatal("replacement removed", err)
	}
}
