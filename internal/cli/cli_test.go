package cli

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"poudriere/internal/config"
)

func TestOffline(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "data/logs/bulk/j-default/one")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("one", filepath.Join(dir, "../latest")); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{"status": "stopped:done:", "jailname": "j", "ptname": "default", "stats_queued": "1", "started": "100", "ended": "115", "ports.built": "devel/foo foo-1 15"} {
		if err := os.WriteFile(dir+"/.poudriere."+k, []byte(v+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// FreeBSD status measures the file lifetime when no journal is present.
	// Keep the fixture consistent with the 15-second report interval.
	status := filepath.Join(dir, ".poudriere.status")
	st, err := os.Stat(status)
	if err != nil {
		t.Fatal(err)
	}
	if err = os.Chtimes(status, st.ModTime(), st.ModTime().Add(15*time.Second)); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(root+"/poudriere.conf", []byte("NO_ZFS=yes\nBASEFS=\"$HERE\"\n"), 0644); err != nil {
		t.Fatal(err)
	}
	out := root + "/report.html"
	args := []string{"-e", root, "-s", "HERE=" + root, "web", "--export", out, "--master", "j-default"}
	if code, err := Run(t.Context(), args); err != nil || code != 0 {
		t.Fatal(code, err)
	}
	if code, err := Run(t.Context(), args); err == nil || code == 0 {
		t.Fatal("overwrote existing report")
	}
	data, err := os.ReadFile(out)
	if err != nil || !strings.Contains(string(data), "foo-1") {
		t.Fatal(err)
	}
	t.Setenv("POUDRIERE_NATIVE_BUILDERS", "auto")
	rd, wr, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer rd.Close()
	prev := os.Stdout
	os.Stdout = wr
	code, err := Run(t.Context(), []string{"-e", root, "-s", "HERE=" + root, "status", "-afHc", "-j", "j"})
	os.Stdout = prev
	wr.Close()
	var buf bytes.Buffer
	buf.ReadFrom(rd)
	if err != nil || code != 0 || buf.String() != "-\tdefault\tj\tone\tdone\t1\t0\t0\t1\t0\t0\t0\t0\t00:00:15\n" {
		t.Fatal(code, err, buf.String())
	}
}

func TestImportedPorts(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(root+"/poudriere.conf", []byte("NO_ZFS=yes\n"), 0600); err != nil {
		t.Fatal(err)
	}
	tree, err := filepath.Abs("../../test-ports/default")
	if err != nil {
		t.Fatal(err)
	}
	args := []string{"-c", "-m", "null", "-M", tree}
	o := config.Options{Etc: root}
	if code, err := manage(t.Context(), o, "ports", args, false); err != nil || code != 0 {
		t.Fatal(code, err)
	}
	if code, _ := manage(t.Context(), o, "ports", args, false); code != 2 {
		t.Fatal("duplicate import accepted")
	}
	data, err := os.ReadFile(root + "/poudriere.d/ports/default/mnt")
	if err != nil || strings.TrimSpace(string(data)) != tree {
		t.Fatal(string(data), err)
	}
	if code, err := manage(t.Context(), o, "ports", []string{"-lnq"}, false); err != nil || code != 0 {
		t.Fatal(code, err)
	}
}
