package main

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"testing"
)

// Exercise the real exit and stderr paths, including errors printed by
// the configuration shell and errors returned to main.
func TestCommandErrors(t *testing.T) {
	if os.Getenv("POUDRIERE_TEST_CLI") == "1" {
		os.Args = append([]string{"poudriere"}, flag.Args()...)
		main()
		return
	}
	etc := t.TempDir()
	if err := os.WriteFile(etc+"/poudriere.conf", []byte("NO_ZFS=yes\nBASEFS="+etc+"\n"), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		args []string
		code int
		want string
	}{
		{[]string{"jail", "-c", "-j", "current", "-a", "amd64", "-m", "null", "-S", "/usr/src"}, 64,
			"Error: jail create: -m null requires -M to specify the existing jail root"},
		{[]string{"jail", "-i", "-j", "absent"}, 1, "Error: jail info: no such jail: absent"},
		{[]string{"ports", "-u", "-p", "absent"}, 2, "Error: ports update: no such ports tree: absent"},
		{[]string{"bulk", "-njabsent", "misc/test"}, 1, "[Dry Run] Error: bulk: no such jail: absent"},
		{[]string{"status", "-afH"}, 1, "Error: status: log directory does not exist: " + etc + "/data/logs/bulk"},
		{[]string{"-s", "MFSSIZE=1g", "-s", "USE_TMPFS=yes", "status", "-afH"}, 64,
			"Error: poudriere.conf: cannot combine USE_TMPFS and MFSSIZE"},
		{[]string{"api", "err 7 'bad value'"}, 7, "Error: api: bad value"},
		{[]string{"api", "run_hook -z custom start"}, 64, "Error: api: run_hook: unknown option -z"},
		{[]string{"web", "--master", "test"}, 64, "Error: web: --master and --build require --export"},
	} {
		args := []string{"-test.run=^TestCommandErrors$", "--", "-N", "-e", etc}
		cmd := exec.CommandContext(t.Context(), os.Args[0], append(args, tc.args...)...)
		cmd.Env = append(os.Environ(), "POUDRIERE_TEST_CLI=1", "VERBOSE=0", "POUDRIERE_NATIVE_BUILDERS=auto")
		var stderr bytes.Buffer
		cmd.Stderr = &stderr
		out, err := cmd.Output()
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != tc.code || len(out) != 0 || stderr.String() != tc.want+"\n" {
			t.Errorf("%v: %v, stdout %q, stderr %q; want exit %d and %q", tc.args, err, out, stderr.String(), tc.code, tc.want)
		}
	}
}
