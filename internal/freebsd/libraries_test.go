package freebsd

import (
	"poudriere/internal/engine"
	"testing"
)

func TestLibraryChecks(t *testing.T) {
	c := libraryChecks{base: map[string]bool{"libc.so.7": true}, ignore: []string{"bootstrap-*"}}
	for _, tc := range []struct{ pkg, lib, provided, want string }{
		{"app-1", "libc.so.7", "", ""},
		{"app-1", "libfoo.so.1", "libfoo.so.1", ""},
		{"app-1", "libfoo.so.1", "", "libfoo.so.1"},
		{"bootstrap-app-1", "libfoo.so.1", "libbar.so.1", ""},
		{"bootstrap-app-1", "libfoo.so.1", "libfoo.so.10.2.1", "libfoo.so.1"},
	} {
		if got := c.missing(tc.pkg, []string{tc.lib}, map[string]bool{tc.provided: true}); got != tc.want {
			t.Errorf("%+v got %q", tc, got)
		}
	}
}
func TestVersionlessDependencies(t *testing.T) {
	task := func(dep, origin string) engine.Task {
		return engine.Task{Package: "tool-1", Origin: "misc/tool", Runtime: []string{dep}, RuntimeOrigins: map[string]string{dep: origin}, Deps: []string{dep, "pkg-1"}}
	}
	next := task("test-lib-2,1", "misc/lib@fast")
	for _, tc := range []struct {
		dep, origin string
		ok          bool
	}{
		{"test-lib-1", "misc/lib@fast", true},
		{"test-lib-1", "misc/lib@slow", false},
		{"test-lib-devel-1", "misc/lib@fast", false},
	} {
		old := task(tc.dep, tc.origin)
		if got := alignDependencies(&old, next); got != tc.ok || got && !engine.SameTask(old, next) {
			t.Errorf("%+v %v", tc, got)
		}
	}
}

func TestGitDirtyDirectories(t *testing.T) {
	dirs := dirtyDirectories(" M misc/app/Makefile\x00?? misc/dep/notes\x00!! misc/dep/work/Makefile.local\x00 M misc/dep/patch.orig\x00")
	if !dirs["misc/app"] || len(dirs) != 1 {
		t.Fatal(dirs)
	}
	dirs = dirtyDirectories("?? misc/dep/files/patch test\x00!! Makefile.local\x00")
	if !dirs["misc/dep"] || !dirs["."] {
		t.Fatal(dirs)
	}
}
