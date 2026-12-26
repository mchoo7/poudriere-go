package freebsd

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestCpdupSearchPath(t *testing.T) {
	prefix := t.TempDir()
	private := filepath.Join(prefix, "libexec", "poudriere")
	inherited := filepath.Join(prefix, "other tools")
	for _, dir := range []string{private, inherited} {
		if err := os.MkdirAll(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	const standard = "/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/sbin:/usr/local/bin"
	for _, exe := range []string{"bin/poudriere", "sbin/poudriered", "poudriere"} {
		first := private
		if exe == "poudriere" {
			first = prefix
		}
		if got := cpdupPath(filepath.Join(prefix, exe), inherited); got != first+":"+standard+":"+inherited {
			t.Fatal(got)
		}
	}
	// Isolate the search from any system cpdup installed on the test host.
	path := private + "::.:" + inherited
	t.Chdir(prefix)
	run := func() error { return cpdup(t.Context(), path, "/source", "/target", "") }
	install := func(dir, script string) {
		t.Helper()
		if err := os.WriteFile(dir+"/cpdup", []byte("#!/bin/sh\n"+script+"\n"), 0755); err != nil {
			t.Fatal(err)
		}
	}
	install(prefix, "exit 15")
	if err := run(); !errors.Is(err, exec.ErrNotFound) {
		t.Fatalf("unexpected working directory lookup: %v", err)
	}
	install(inherited, "exit 0")
	if err := run(); err != nil {
		t.Fatal(err)
	}
	install(private, "exit 9")
	var failure *exec.ExitError
	if err := run(); !errors.As(err, &failure) || failure.ExitCode() != 9 {
		t.Fatalf("expected private cpdup failure without retry, got %v", err)
	}
}

func TestCloneContents(t *testing.T) {
	tools := os.Getenv("POUDRIERE_TEST_TOOLS")
	if tools == "" {
		tools = t.TempDir()
		if out, err := exec.Command("../../scripts/build-cpdup.sh", tools).CombinedOutput(); err != nil {
			t.Fatalf("build cpdup: %s: %v", out, err)
		}
	}
	t.Setenv("PATH", tools)
	dir := t.TempDir()
	src, dst := dir+"/template:1", dir+"/builder 01"
	if err := os.Mkdir(src, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(src+"/a", []byte("source"), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(src+"/a", src+"/b"); err != nil {
		t.Fatal(err)
	}
	if err := CopyTree(t.Context(), src, dst); err != nil {
		t.Fatal(err)
	}
	stat := func(path string) os.FileInfo {
		t.Helper()
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		return info
	}
	if !os.SameFile(stat(dst+"/a"), stat(dst+"/b")) || os.SameFile(stat(src+"/a"), stat(dst+"/a")) {
		t.Fatal("unexpected hard links")
	}
	if err := os.Symlink(dst, dir+"/alias"); err != nil {
		t.Fatal(err)
	}
	for _, pair := range [][2]string{{src, src}, {src, dir}, {dir, dst}, {src, dir + "/alias"}, {src, "/"}} {
		if err := CloneContents(t.Context(), pair[0], pair[1], ""); err == nil {
			t.Error("accepted", pair)
		}
	}
}

func TestCpdupArguments(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "src:host")
	if err := os.Mkdir(src, 0755); err != nil {
		t.Fatal(err)
	}
	exe := dir + "/cpdup"
	if err := os.WriteFile(exe, []byte("#!/bin/sh\nprintf '%s\\n' \"$@\" > \"$0.args\"\n"), 0555); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ file, options string }{
		{"", ""},
		{src + "/.cpignore", "-x\n"},
		{dir + "/my list", "-X\n" + dir + "/my list\n"},
	} {
		if tc.file != "" {
			if err := os.WriteFile(tc.file, []byte(".svn\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		if err := cpdup(t.Context(), dir, src, dir+"/new jail", tc.file); err != nil {
			t.Fatal(err)
		}
		got, err := os.ReadFile(exe + ".args")
		if err != nil || string(got) != "-i0\n-o\n"+tc.options+src+"\n"+dir+"/new jail\n" {
			t.Fatal(string(got), err)
		}
	}
}
