package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"syscall"
	"testing"
	"time"
)

func TestBuildCoordination(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	root := t.TempDir()
	active, done, err := coordinate(ctx, root, "j-t")
	if err != nil {
		t.Fatal(err)
	}
	if got := coordinatorPID(root, "j-t"); got != os.Getpid() {
		t.Fatalf("active PID = %d", got)
	}
	if _, _, e := coordinate(ctx, root, "j-t"); !errors.Is(e, syscall.EWOULDBLOCK) {
		t.Fatal(e)
	}
	other, closeOther, err := coordinate(ctx, root, "j-t-extra")
	if err != nil {
		t.Fatal(err)
	}
	defer closeOther()
	go func() {
		<-active.Done()
		done()
	}()
	if stopped, err := stopBuild(ctx, root, "j-t"); !stopped || err != nil {
		t.Fatal(stopped, err)
	}
	if other.Err() != nil || !errors.Is(active.Err(), context.Canceled) {
		t.Fatal(other.Err(), active.Err())
	}
	if stopped, err := stopBuild(ctx, root, "j-t"); stopped || err != nil {
		t.Fatal(stopped, err)
	}
	if got := coordinatorPID(root, "j-t"); got != 0 {
		t.Fatalf("idle PID = %d", got)
	}
	// An unclean exit leaves an unused pipe. It should not receive
	// another build's cancellation or prevent recovery.
	pipe := root + "/.go-running/j-t/stop"
	if err = syscall.Mkfifo(pipe, 0600); err != nil {
		t.Fatal(err)
	}
	if stopped, err := stopBuild(ctx, root, "j-t"); stopped || err != nil {
		t.Fatal(stopped, err)
	}
	_, finish, err := coordinate(ctx, root, "j-t")
	if err != nil {
		t.Fatal(err)
	}
	finish()
	if err = os.Symlink("/dev/null", pipe); err != nil {
		t.Fatal(err)
	}
	if _, _, err = coordinate(ctx, root, "j-t"); err == nil {
		t.Fatal("followed symlink")
	}
}

func TestSharedStartup(t *testing.T) {
	dir := t.TempDir()
	path := dir + "/lock-poudriere-shared-jail_start_j-default"
	lock, err := sharedStartup(dir, "j-default")
	if err != nil {
		t.Fatal(err)
	}
	if lock.Name() != path+".flock" {
		t.Fatal(lock.Name())
	}
	busy := func() {
		t.Helper()
		if f, err := sharedStartup(dir, "j-default"); !errors.Is(err, syscall.EWOULDBLOCK) {
			if f != nil {
				f.Close()
			}
			t.Fatalf("expected startup lock, got %v", err)
		}
	}
	busy()
	lock.Close()
	// The original releases the file lock as soon as it owns the directory.
	if err := os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	pid := []byte(fmt.Sprintln(os.Getpid()))
	if err := os.WriteFile(path+".pid", pid, 0600); err != nil {
		t.Fatal(err)
	}
	busy()
	if err := os.WriteFile(path+".pid", []byte("2147483647\n"), 0600); err != nil {
		t.Fatal(err)
	}
	lock, err = sharedStartup(dir, "j-default")
	if err != nil {
		t.Fatal(err)
	}
	lock.Close()
	if st, err := os.Stat(path); err != nil || !st.IsDir() {
		t.Fatal("changed original lock directory")
	}
	if err = os.Remove(path + ".pid"); err != nil {
		t.Fatal(err)
	}
	if err = os.Symlink("/dev/null", path+".pid"); err != nil {
		t.Fatal(err)
	}
	if _, err = sharedStartup(dir, "j-default"); err == nil {
		t.Fatal("accepted symlink pidfile")
	}
}
