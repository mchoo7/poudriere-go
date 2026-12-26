// Package testutil provides process-level recovery tests. Only test
// binaries import this package.
package testutil

import (
	"errors"
	"os"
	"os/exec"
	"regexp"
	"syscall"
	"testing"
)

// Crash re-executes the selected test and requires an actual SIGKILL at the
// requested boundary. The parent reopens the files with fresh connections.
func Crash(t *testing.T, child func(root string, kill func())) string {
	t.Helper()
	const key = "POUDRIERE_TEST_CRASH_ROOT"
	if root := os.Getenv(key); root != "" {
		child(root, func() {
			if err := syscall.Kill(os.Getpid(), syscall.SIGKILL); err != nil {
				panic(err)
			}
			select {}
		})
		t.Fatal("did not reach crash point")
	}
	root := t.TempDir()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), exe, "-test.run=^"+regexp.QuoteMeta(t.Name())+"$")
	cmd.Env = append(os.Environ(), key+"="+root)
	output, err := cmd.CombinedOutput()
	var status *exec.ExitError
	if !errors.As(err, &status) || status.Sys().(syscall.WaitStatus).Signal() != syscall.SIGKILL || t.Context().Err() != nil {
		t.Fatalf("expected SIGKILL: %v\n%s", err, output)
	}
	return root
}
