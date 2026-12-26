package freebsd

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"poudriere/internal/config"
	"poudriere/internal/engine"
)

func TestWorkSettings(t *testing.T) {
	l := Layout{MakeConf: []byte("BATCH=no\n"), Overlays: []tree{{target: "/overlays/first"}}}
	cfg := string(l.portMakeConf())
	if !strings.Contains(cfg, "OVERLAYS+=/overlays/first\nFORCE_PACKAGE=yes\nPACKAGE_BUILDING=yes\nPACKAGE_BUILDING_FLAVORS=yes\nBATCH=no\n") {
		t.Fatal(cfg)
	}
	l.Settings = config.Settings{NoPackageBuilding: true, NoForcePackage: true}
	if strings.Contains(string(l.portMakeConf()), "PACKAGE_BUILDING") || strings.Contains(string(l.portMakeConf()), "FORCE_PACKAGE") {
		t.Fatal("package building disabled")
	}
	p := Pool{SaveWork: t.TempDir()}
	task := engine.Task{Package: "foo-1", Origin: "cat/foo@lite"}
	for ext, flag := range map[string]string{"tar": "", "tgz": "-z", "tbz": "-j", "txz": "-J", "tzst": "--zstd"} {
		p.WorkFormat = ext
		p.cmd = func(_ context.Context, out, _ io.Writer, _ string, args ...string) error {
			if args[1] == "/usr/bin/tar" {
				if strings.Join(args[4:], " ") != strings.TrimSpace(flag+" -C /wrkdirs/usr/ports/cat/foo -- work-lite") {
					t.Fatal(args)
				}
				_, e := io.WriteString(out, "archive")
				return e
			}
			if !strings.Contains(strings.Join(args, " "), "FLAVOR=lite -V $"+"{WRKDIR}") {
				t.Fatal(args)
			}
			_, e := io.WriteString(out, "/wrkdirs/usr/ports/cat/foo/work-lite\n")
			return e
		}
		if e := p.archive(t.Context(), "j", task, io.Discard); e != nil {
			t.Fatal(e)
		}
		if b, e := os.ReadFile(filepath.Join(p.SaveWork, "foo-1."+ext)); e != nil || string(b) != "archive" {
			t.Fatal(e)
		}
	}
	if p.shouldSave(task, &engine.PhaseFailure{Phase: "fetch"}) || !p.shouldSave(task, &engine.PhaseFailure{Phase: "package"}) {
		t.Fatal("wrong archive phase")
	}
}

func TestLegacyManifest(t *testing.T) {
	body := "name=demo; version=1.4; origin=cat/demo; arch=freebsd:14:x86:64; prefix=/usr/local; options { DOCS=off; } deps { libtest {origin=cat/libtest; version=\"2.0\";} } shlibs_required [ \"libtest.so.2\" ]"
	p := Pool{}
	p.cmd = func(_ context.Context, out, _ io.Writer, _ string, args ...string) error {
		if args[len(args)-1] == "+COMPACT_MANIFEST" {
			return errors.New("not found")
		}
		_, e := io.WriteString(out, body)
		return e
	}
	m, ok := p.readManifest(t.Context(), "worker", "demo-1.4", ".txz")
	if !ok || m.ABI != "FreeBSD:14:amd64" || m.Options["DOCS"] != "off" || m.Deps["libtest"].Version != "2.0" || len(m.Requires) != 1 {
		t.Fatal(m)
	}
	for _, bad := range []string{body + " .include \"file\"", body + " name=test;", strings.Replace(body, "x86:64", "unrecognized", 1), strings.Replace(body, "cat/demo", "../test", 1)} {
		if _, ok := decodeManifest(t.Context(), "demo-1.4", []byte(bad)); ok {
			t.Error("accepted", bad)
		}
	}
}
