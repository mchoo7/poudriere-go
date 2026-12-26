package freebsd

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestScriptSelection(t *testing.T) {
	dir := t.TempDir()
	for path, data := range map[string]string{
		"Makefile":         "SUBDIR += tools\nSUBDIR += missing\n",
		"tools/Makefile":   "SUBDIR+= z\nSUBDIR += lost\nSUBDIR += a\n",
		"tools/z/Makefile": "FLAVORS= one two\n",
		"tools/a/Makefile": "",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(dir, path)), 0755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, path), []byte(data), 0644); err != nil {
			t.Fatal(err)
		}
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer root.Close()
	p := Pool{layout: &Layout{Ports: dir, Moved: map[string]string{"tools/old": "tools/z"}}}
	var warnings []string
	warn := func(s string) { warnings = append(warnings, s) }
	got, err := p.scriptOrigins(root, Selection{All: true}, warn)
	if err != nil || !slices.Equal(got, []string{"tools/z", "tools/a"}) || len(warnings) != 1 || !strings.Contains(warnings[0], "tools/lost") {
		t.Fatal(got, err, warnings)
	}
	got, err = p.scriptOrigins(root, Selection{Origins: []string{"tools/old@two~doc", "tools/z@all"}}, warn)
	if err != nil || !slices.Equal(got, []string{"tools/z@two~doc", "tools/z@all"}) {
		t.Fatal(got, err)
	}
}

func TestScriptExecution(t *testing.T) {
	p := Pool{layout: &Layout{}, reference: "test-default"}
	p.cmd = func(_ context.Context, stdout, stderr io.Writer, cmd string, args ...string) error {
		want := []string{"-d", "/usr/ports/cat/port", "test-default", "/usr/bin/env", "PORTSDIR=/usr/ports", "FLAVOR=foo", "SUBPKG=doc", "/tmp/script", "two words", ""}
		if cmd != jexec || stdout != os.Stdout || !slices.Equal(args, want) {
			t.Fatalf("got %s %q", cmd, args)
		}
		for _, chunk := range []string{"fi", "rst\nsecond\n", "partial"} {
			if _, err := io.WriteString(stderr, chunk); err != nil {
				return err
			}
		}
		return nil
	}
	var warnings []string
	err := p.runPortScript(t.Context(), "cat/port@foo~doc", []string{"two words", ""}, func(s string) { warnings = append(warnings, s) })
	const prefix = "(cat/port@foo~doc): "
	if err != nil || !slices.Equal(warnings, []string{prefix + "first", prefix + "second", prefix + "partial"}) {
		t.Fatal(err, warnings)
	}
}
