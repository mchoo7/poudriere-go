package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// locked_mkdir in the original implementation serializes directory and PID
// updates with O_EXLOCK on this file. Keep the lock through cleanup so
// startup and teardown gaps between live jails are also protected.
// Never remove the shell's lock directory, even after a crash.
func sharedStartup(dir, master string) (*os.File, error) {
	if !filepath.IsAbs(dir) || !validSet(master) {
		return nil, errors.New("invalid shared startup lock path")
	}
	if err := os.MkdirAll(dir, 0755); err != nil {
		return nil, err
	}
	base := filepath.Join(dir, "lock-poudriere-shared-jail_start_"+master)
	f, err := os.OpenFile(base+".flock", os.O_RDONLY|os.O_CREATE|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0644)
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			f.Close()
		}
	}()
	if info, err := f.Stat(); err != nil || !info.Mode().IsRegular() {
		return nil, fmt.Errorf("unsafe startup lock %s", f.Name())
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return nil, err
	}
	if st, err := os.Lstat(base); err == nil {
		if !st.IsDir() {
			return nil, fmt.Errorf("unsafe lock directory %s", base)
		}
		file, err := os.OpenFile(base+".pid", os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err == nil {
			defer file.Close()
			if info, e := file.Stat(); e != nil || !info.Mode().IsRegular() {
				return nil, fmt.Errorf("invalid startup pidfile %s", file.Name())
			}
			raw, err := io.ReadAll(io.LimitReader(file, 32))
			if err != nil {
				return nil, err
			}
			pid, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 32)
			if err != nil || pid < 1 || !errors.Is(syscall.Kill(int(pid), 0), syscall.ESRCH) {
				return nil, syscall.EWOULDBLOCK
			}
		} else if !os.IsNotExist(err) {
			return nil, err
		}
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	ok = true
	return f, nil
}

func lockMaster(data, master string) (*os.File, error) {
	path := filepath.Join(data, ".go-running", master)
	if err := os.MkdirAll(path, 0755); err != nil {
		return nil, err
	}
	return lockDir(path)
}

// The coordinator holds a directory lock from before
// recovery until teardown. A FIFO lets jail -k cancel just this build without
// relying on a saved PID or a long-lived daemon.
func coordinate(ctx context.Context, data, master string) (context.Context, func(), error) {
	lock, err := lockMaster(data, master)
	if err != nil {
		return ctx, nil, err
	}
	pipe := filepath.Join(lock.Name(), "stop")
	// Read-only status queries can associate the coordinator's private
	// jail names with a master. Only the FIFO can request cancellation.
	owner := filepath.Join(lock.Name(), "pid")
	tmp, e := os.CreateTemp(lock.Name(), ".pid-")
	if e != nil {
		lock.Close()
		return ctx, nil, e
	}
	defer os.Remove(tmp.Name())
	_, e = fmt.Fprintln(tmp, os.Getpid())
	if e = errors.Join(e, tmp.Chmod(0644), tmp.Close()); e == nil {
		e = os.Rename(tmp.Name(), owner)
	}
	if e != nil {
		lock.Close()
		return ctx, nil, e
	}
	if err = syscall.Mkfifo(pipe, 0600); err != nil && !os.IsExist(err) {
		lock.Close()
		return ctx, nil, err
	}
	// An unclean exit leaves the FIFO, but no open readers or queued data.
	f, err := openStop(pipe, os.O_RDWR)
	if err != nil {
		lock.Close()
		return ctx, nil, err
	}
	child, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var request [1]byte
		if n, _ := f.Read(request[:]); n == 1 {
			cancel()
		}
	}()
	return child, func() {
		cancel()
		f.Close()
		<-done
		os.Remove(pipe)
		os.Remove(owner)
		lock.Close()
	}, nil
}

// A leftover FIFO or PID alone is not evidence of a live process.
func coordinatorPID(data, master string) int {
	dir := filepath.Join(data, ".go-running", master)
	if !validSet(master) {
		return 0
	}
	lock, err := os.Open(dir)
	if err != nil {
		return 0
	}
	defer lock.Close()
	if !errors.Is(syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB), syscall.EWOULDBLOCK) {
		return 0
	}
	if st, err := os.Lstat(filepath.Join(dir, "stop")); err != nil || st.Mode()&os.ModeNamedPipe == 0 {
		return 0
	}
	pid, _ := strconv.Atoi(field(dir, "pid"))
	return pid
}

func openStop(path string, mode int) (*os.File, error) {
	st, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if st.Mode()&os.ModeNamedPipe == 0 {
		return nil, fmt.Errorf("expected a FIFO at %s", path)
	}
	return os.OpenFile(path, mode|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
}

func stopBuild(ctx context.Context, data, master string) (bool, error) {
	path := filepath.Join(data, ".go-running", master)
	lock, err := os.Open(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	tick := time.NewTicker(50 * time.Millisecond)
	defer tick.Stop()
	sent := false
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB)
		if err == nil {
			return sent, nil
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return false, err
		}
		if !sent {
			f, e := openStop(filepath.Join(path, "stop"), os.O_WRONLY)
			if e == nil {
				_, e = f.Write([]byte{1})
				f.Close()
				if e != nil {
					return false, e
				}
				sent = true
			} else if !os.IsNotExist(e) && !errors.Is(e, syscall.ENXIO) {
				return false, e
			}
		}
		select {
		case <-ctx.Done():
			return sent, ctx.Err()
		case <-tick.C:
		}
	}
}

// Keep existing coordinator and build locks until the registry and data have
// been removed. The caller serializes changes to the jail registry.
func guardJailDeletion(ctx context.Context, data, jail string) (func(), error) {
	var held []*os.File
	release := func() {
		for _, f := range held {
			f.Close()
		}
	}
	busy := fmt.Errorf("jail is running: %s", jail)
	for _, dir := range []string{".go-running", "logs/bulk"} {
		root := filepath.Join(data, dir)
		entries, err := os.ReadDir(root)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			release()
			return nil, err
		}
		for _, entry := range entries {
			if !entry.IsDir() || !strings.HasPrefix(entry.Name(), jail+"-") {
				continue
			}
			path := filepath.Join(root, entry.Name())
			if dir == "logs/bulk" {
				path = filepath.Join(path, ".build.lock")
			}
			f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if os.IsNotExist(err) {
				continue
			}
			if err == nil {
				held = append(held, f)
				err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
			}
			if err != nil {
				release()
				if errors.Is(err, syscall.EWOULDBLOCK) {
					return nil, busy
				}
				return nil, err
			}
		}
	}
	if runtime.GOOS == "freebsd" {
		out, err := exec.CommandContext(ctx, "/usr/sbin/jls", "-d", "name").Output()
		if err != nil {
			release()
			return nil, err
		}
		for _, name := range strings.Fields(string(out)) {
			if strings.HasPrefix(name, jail+"-") {
				release()
				return nil, busy
			}
		}
	}
	return release, nil
}
