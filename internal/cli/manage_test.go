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

func TestMissingJailDeleteRespectsLocks(t *testing.T) {
	for _, path := range []string{".go-running/orphan-default", "logs/bulk/orphan-default/.build.lock"} {
		t.Run(path, func(t *testing.T) {
			root := t.TempDir()
			fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
			fixture(t, root, "data/packages/orphan-default/All/p.pkg", "keep")
			fixture(t, root, "data/logs/bulk/orphan-default/.build.lock", "")
			if err := os.MkdirAll(root+"/data/.go-running/orphan-default", 0755); err != nil {
				t.Fatal(err)
			}
			lock, err := lockDir(root + "/data/" + path)
			if err != nil {
				t.Fatal(err)
			}
			defer lock.Close()
			code, _ := manage(t.Context(), config.Options{Etc: root}, "jail", []string{"-dy", "-j", "orphan", "-C", "all"}, false)
			if code != 1 || field(root, "data/packages/orphan-default/All/p.pkg") != "keep" {
				t.Fatal("deleted busy jail", code)
			}
		})
	}
}

func TestRemoveStaleJailMounts(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	fixture(t, root, "poudriere.d/jails/orphan-other/method", "null")
	for _, master := range []string{"orphan-default", "orphan-other-default", "other-default"} {
		fixture(t, root, "data/.m/"+master+"/ref/file", "keep")
	}
	rc, err := manage(t.Context(), config.Options{Etc: root}, "jail", []string{"-dy", "-j", "orphan"}, false)
	if rc != 0 || err != nil {
		t.Fatal(rc, err)
	}
	if _, err := os.Stat(root + "/data/.m/orphan-default"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	for _, master := range []string{"orphan-other-default", "other-default"} {
		if field(root, "data/.m/"+master+"/ref/file") != "keep" {
			t.Fatal(master)
		}
	}
}

func TestJailRenameInvalidatesCache(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	fixture(t, root, "poudriere.d/jails/oldjail/mnt", root+"/world")
	fixture(t, root, "data/cache/oldjail-default/file", "stale")
	fixture(t, root, "data/.m/oldjail-default/ref/file", "keep")
	rc, err := manage(t.Context(), config.Options{Etc: root}, "jail", []string{"-j", "oldjail", "-r", "newjail"}, false)
	if rc != 0 || err != nil {
		t.Fatal(rc, err)
	}
	if _, err := os.Stat(root + "/data/cache/oldjail-default"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if field(root, "data/.m/oldjail-default/ref/file") != "keep" {
		t.Fatal("removed mount")
	}
}

func TestLegacyDeletionOwnership(t *testing.T) {
	for _, kind := range []string{"jail", "ports"} {
		for _, custom := range []bool{true, false} {
			root := t.TempDir()
			fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
			dir, opt := "jails", "-j"
			if kind == "ports" {
				dir, opt = "ports", "-p"
			}
			mnt := root + "/" + dir + "/legacy"
			if custom {
				mnt = root + "/checkout"
			}
			fixture(t, mnt, "keep", "data")
			reg := root + "/poudriere.d/" + dir + "/legacy"
			for k, v := range map[string]string{"mnt": mnt, "method": "git+https", "created_fs": "1"} {
				fixture(t, reg, k, v)
			}
			rc, err := manage(t.Context(), config.Options{Etc: root}, kind, []string{"-dy", opt, "legacy"}, false)
			if rc != 0 || err != nil {
				t.Fatal(rc, err)
			}
			if _, err := os.Stat(mnt); os.IsNotExist(err) == custom {
				t.Fatal(kind, custom, err)
			}
		}
	}
}

func TestImportedJailVersion(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	fixture(t, root, "world/bin/freebsd-version", `USERLAND_VERSION="15.1-RELEASE"`)
	fixture(t, root, "world/usr/bin/make", "")
	fixture(t, root, "world/etc/login.conf", "")
	fixture(t, root, "source/sys/conf/newvers.sh", "REVISION=\"16.0\"\nBRANCH=\"CURRENT\"\nexit 1")
	fixture(t, root, "world/usr/src/sys/conf/newvers.sh", "REVISION=15.2\nBRANCH=STABLE")
	for _, test := range []struct {
		name, want string
		extra      []string
	}{
		{"internal", "15.2-STABLE", nil},
		{"external", "16.0-CURRENT", []string{"-S", root + "/source"}},
		{"override", "16.0-CURRENT", []string{"-S", root + "/source", "-v", "14.5-RELEASE"}},
	} {
		args := append([]string{"-cj", test.name, "-mnull", "-M", root + "/world"}, test.extra...)
		code, err := manage(t.Context(), config.Options{Etc: root}, "jail", args, false)
		if code != 0 || err != nil || field(root, "poudriere.d/jails/"+test.name+"/version") != test.want {
			t.Fatal(test.name, code, err)
		}
	}
}

func TestImportedJailLoginConf(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	fixture(t, root, "world/usr/bin/make", "")
	args := []string{"-cj", "imported", "-mnull", "-M", root + "/world", "-v", "14.5"}
	o := config.Options{Etc: root}
	if code, _ := manage(t.Context(), o, "jail", args, false); code != 1 {
		t.Fatal(code)
	}
	fixture(t, root, "world/etc/login.conf", "")
	if err := os.Remove(root + "/world/usr/bin/make"); err != nil {
		t.Fatal(err)
	}
	if code, err := manage(t.Context(), o, "jail", args, false); code != 0 || err != nil {
		t.Fatal(code, err)
	}
}

func TestSourceRegistration(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	fixture(t, root, "world/etc/login.conf", "")
	src := root + "/src"
	args := []string{"-cj", "j", "-mnull", "-M", root + "/world", "-v", "15.1", "-S", src}
	o := config.Options{Etc: root}
	if code, _ := manage(t.Context(), o, "jail", args, false); code == 0 {
		t.Fatal("accepted missing source")
	}
	fixture(t, src, "Makefile", "")
	if code, err := manage(t.Context(), o, "jail", args, false); code != 0 || err != nil || field(root, "poudriere.d/jails/j/srcpath") != src {
		t.Fatal(code, err)
	}
}

func TestPortsNullUpdate(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	dir := root + "/poudriere.d/ports/externalports"
	fixture(t, dir, "mnt", root+"/tree")
	fixture(t, dir, "method", "null")
	fixture(t, dir, "timestamp", "1")
	fixture(t, root, "poudriere.d/hooks/ports_update.sh", `echo "$PTNAME $1" > "$POUDRIERED/event"`)
	code, err := manage(t.Context(), config.Options{Etc: root}, "ports", []string{"-u", "-p", "externalports"}, false)
	if code != 0 || err != nil || field(dir, "timestamp") == "1" || field(root, "poudriere.d/event") != "externalports done" {
		t.Fatal(code, err)
	}
}

func TestPortsNoneAlias(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	code, err := manage(t.Context(), config.Options{Etc: root}, "ports", []string{"-c", "-p", "local", "-m", "none", "-M", t.TempDir()}, false)
	if code != 0 || err != nil || field(root, "poudriere.d/ports/local/method") != "null" {
		t.Fatal(code, err)
	}
}

func TestRejectDottedNames(t *testing.T) {
	for kind, opt := range map[string]string{"ports": "-p", "jail": "-j"} {
		code, _ := manage(t.Context(), config.Options{Etc: t.TempDir()}, kind, []string{"-c", opt, "a.b", "-mnull", "-M", t.TempDir()}, false)
		if code != 1 {
			t.Fatal(kind, code)
		}
	}
}

func TestNonInteractiveDelete(t *testing.T) {
	dev, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	old := os.Stdin
	os.Stdin = dev
	defer func() { os.Stdin = old; dev.Close() }()
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	for kind, opt := range map[string]string{"ports": "-p", "jail": "-j"} {
		dir := root + "/poudriere.d/" + map[string]string{"ports": "ports", "jail": "jails"}[kind] + "/noninteractive"
		fixture(t, dir, "mnt", t.TempDir())
		fixture(t, dir, "method", "null")
		code, err := manage(t.Context(), config.Options{Etc: root}, kind, []string{"-d", opt, "noninteractive"}, false)
		if code != 0 || err != nil {
			t.Fatal(code, err)
		}
		if _, err = os.Stat(dir); !os.IsNotExist(err) {
			t.Fatal(kind, err)
		}
	}
}

func TestReplaceRelease(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "usr/bin/make", "original")
	fixture(t, root, "obsolete", "obsolete")
	if err := replaceRelease(t.Context(), root, "", func(p string) error {
		fixture(t, p, "partial", "partial")
		return nil
	}); err == nil || field(root, "usr/bin/make") != "original" {
		t.Fatal("failed replacement lost jail", err)
	}
	if err := replaceRelease(t.Context(), root, "", func(p string) error {
		fixture(t, p, "usr/bin/make", "updated")
		return nil
	}); err != nil || field(root, "usr/bin/make") != "updated" {
		t.Fatal(err)
	}
	if entries, err := os.ReadDir(root); err != nil || len(entries) != 1 {
		t.Fatal(entries, err)
	}
}
