package ucl

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestPolicy(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "access rules")
	load := func(content string) ([]byte, error) {
		t.Helper()
		if err := os.WriteFile(path, []byte(content), 0600); err != nil {
			t.Fatal(err)
		}
		return DaemonConfig(path)
	}
	const rules = `{"command":{"bulk":{"user":"a","user":["b","c"]}},"command":{"testport":{"group":"d"}}}`
	if out, err := load("/* policy */ " + rules + "; # complete"); err != nil || string(out) != rules {
		t.Fatal(string(out), err)
	}
	for _, bad := range []string{"{", "{}{}", "/*", "{}; /*", "x=1\x00y=2", strings.Repeat(" ", documentLimit) + "{}"} {
		if _, err := load(bad); err == nil {
			t.Errorf("accepted invalid input of length %d", len(bad))
		}
	}
	if _, err := DaemonConfig(dir); err == nil {
		t.Fatal("accepted a directory")
	}
	if out, err := load(rules); err != nil || string(out) != rules {
		t.Fatal("failed to recover after invalid input", err)
	}
}

func TestRelativeIncludes(t *testing.T) {
	// Same filenames in different directories. Calls may overlap and must
	// never rely on a process-wide chdir or leak a parser between policies.
	before, err := os.Getwd()
	if err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for i := 1; i <= 8; i++ {
		dir := t.TempDir()
		path := filepath.Join(dir, "config")
		if err := os.WriteFile(path, []byte(".try_include \"absent\"\n.include \"rules\"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "rules"), []byte(fmt.Sprintf("USER=%d", i)), 0600); err != nil {
			t.Fatal(err)
		}
		wg.Go(func() {
			for range 10 {
				data, err := DaemonConfig(path)
				if err != nil || string(data) != fmt.Sprintf(`{"user":%d}`, i) {
					t.Errorf("policy %d: %s, %v", i, data, err)
					return
				}
			}
		})
	}
	wg.Wait()
	if after, err := os.Getwd(); err != nil || after != before {
		t.Fatal(after, err)
	}
}

func TestIncludeSearchDirectory(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "policies"), 0700); err != nil {
		t.Fatal(err)
	}
	for name, text := range map[string]string{
		"config":         `.include(path=["policies"]) "rules"`,
		"policies/rules": "user=7",
	} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if out, err := DaemonConfig(filepath.Join(dir, "config")); err != nil || string(out) != `{"user":7}` {
		t.Fatal(string(out), err)
	}
}

func TestRestrictedData(t *testing.T) {
	file := filepath.Join(t.TempDir(), "rules")
	if err := os.WriteFile(file, []byte("name=bad"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, input := range []string{
		".include \"" + file + "\";",
		".try_include \"" + file + "\";",
		".load(key=name) \"" + file + "\";",
		"x=\x00", "x=\xff", "x=" + strings.Repeat("[", 70) + "1" + strings.Repeat("]", 70),
		"x=" + strings.Repeat("a", documentLimit),
		// Expansion of unquoted values and object keys exceeds the cap.
		"x=" + strings.Repeat("a", documentLimit-2),
	} {
		if _, err := QueueData([]byte(input)); err == nil {
			t.Errorf("accepted invalid queue data of length %d", len(input))
		}
		if _, err := PackageManifest(t.Context(), []byte(input)); err == nil {
			t.Errorf("accepted invalid manifest of length %d", len(input))
		}
	}
	out, err := PackageManifest(t.Context(), []byte("name=demo; version=1.4; options { DOCS=off; }"))
	if err != nil || string(out) != `{"name":"demo","version":"1.4","options":{"DOCS":"off"}}` {
		t.Fatal(string(out), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := PackageManifest(ctx, []byte("name=test;")); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	input := []byte(`{"operation":"status","operation":"quit"}`)
	if out, err := QueueData(input); err != nil || !bytes.Equal(out, input) {
		t.Fatal(string(out), err)
	}
}
