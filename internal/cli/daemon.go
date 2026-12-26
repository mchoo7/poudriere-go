package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"poudriere/internal/config"
)

type job struct {
	Command   string `json:"command"`
	Arguments string `json:"arguments"`
	Log       string `json:"log,omitempty"`
	source    string
}

func detach(name string, args ...string) (int, error) {
	exe, err := os.Executable()
	if err != nil {
		return 1, err
	}
	cmd := exec.Command(exe, args...)
	cmd.Args[0] = name
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err = cmd.Start(); err != nil {
		return 1, err
	}
	return result(cmd.Process.Release())
}

func pidLock(path string, kill bool) (*os.File, error) {
	flags := os.O_RDWR | syscall.O_NOFOLLOW | syscall.O_NONBLOCK
	if !kill {
		flags |= os.O_CREATE
	}
	file, err := os.OpenFile(path, flags, 0644)
	if err != nil {
		return nil, err
	}
	valid := false
	defer func() {
		if !valid {
			file.Close()
		}
	}()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return nil, errors.New("invalid pidfile")
	}
	if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 || int(st.Uid) != os.Geteuid() || info.Mode()&0022 != 0 {
		return nil, errors.New("unsafe pidfile")
	}
	err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if kill {
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return nil, os.ErrNotExist
		}
		data, e := io.ReadAll(io.LimitReader(file, 32))
		if e != nil {
			return nil, e
		}
		pid, e := strconv.Atoi(strings.TrimSpace(string(data)))
		if e != nil || pid <= 1 {
			return nil, errors.New("bad daemon PID")
		}
		return nil, syscall.Kill(pid, syscall.SIGTERM)
	}
	if err != nil {
		return nil, err
	}
	if err = file.Truncate(0); err != nil {
		return nil, err
	}
	if _, err = fmt.Fprintln(file, os.Getpid()); err != nil {
		return nil, err
	}
	valid = true
	return file, nil
}

func daemon(ctx context.Context, o config.Options, args []string) (int, error) {
	f, rest, e := parseFlags(args, "knp:")
	if e != nil || len(rest) > 0 {
		return usageError("daemon", e)
	}
	c, e := o.Load()
	if e != nil {
		return 1, e
	}
	pid := cmp.Or(f.get('p'), c.PIDFile, filepath.Join(c.Data, "daemon.pid"))
	if f.has('k') {
		_, e = pidLock(pid, true)
		if os.IsNotExist(e) {
			return 1, nil
		}
		return result(e)
	}
	if !f.has('n') {
		return detach("poudriere", append(os.Args[1:], "-n")...)
	}
	watch := cmp.Or(c.WatchDir, filepath.Join(c.Data, "queue"))
	if e = os.MkdirAll(watch, 0750); e != nil {
		return 1, e
	}
	lock, e := pidLock(pid, false)
	if e != nil {
		return 1, e
	}
	defer lock.Close()
	defer os.Remove(pid)
	ticker := time.NewTicker(250 * time.Millisecond)
	defer ticker.Stop()
	for {
		entries, e := os.ReadDir(watch)
		if e != nil {
			return 1, e
		}
		for _, entry := range entries {
			if !entry.Type().IsRegular() || !validName(entry.Name()) {
				continue
			}
			path := filepath.Join(watch, entry.Name())
			fp, e := os.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if e != nil {
				continue
			}
			data, e := io.ReadAll(io.LimitReader(fp, 65536))
			fp.Close()
			if e != nil || !strings.HasSuffix(string(data), "\n") {
				continue
			}
			for line := range strings.Lines(string(data)) {
				val, ok := strings.CutPrefix(line, "POUDRIERE_ARGS: ")
				parts := strings.Fields(val)
				if !ok || len(parts) == 0 {
					continue
				}
				if !queuedCommand(parts[0]) {
					return 1, errors.New("invalid queued command")
				}
				j := job{Command: parts[0], Arguments: strings.Join(parts[1:], " "), source: entry.Name()}
				if e = j.run(ctx, o.Etc, filepath.Join(c.Data, "logs", "daemon")); e != nil {
					fmt.Fprintln(os.Stderr, e)
				}
				if ctx.Err() != nil {
					return 0, nil
				}
				if e = os.Remove(path); e != nil {
					return 1, e
				}
				break
			}
		}
		select {
		case <-ctx.Done():
			return 0, nil
		case <-ticker.C:
		}
	}
}

func (j job) run(ctx context.Context, etc, logs string) error {
	path := j.Log
	if path == "" {
		if logs == "" {
			path = "/var/log/poudriered.log"
		} else {
			name := cmp.Or(j.source, fmt.Sprintf("%s-%d", j.Command, time.Now().UnixNano()))
			path = filepath.Join(logs, name+".log")
		}
	}
	if err := os.MkdirAll(filepath.Dir(path), 0750); err != nil {
		return err
	}

	file, e := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_APPEND|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0640)
	if e != nil {
		return e
	}
	defer file.Close()
	if st, err := file.Stat(); err != nil || !st.Mode().IsRegular() {
		return errors.New("invalid queue log")
	}
	if j.Log != "" || logs == "" {
		info, e := file.Stat()
		if e != nil {
			return e
		}
		if st, ok := info.Sys().(*syscall.Stat_t); !ok || st.Nlink != 1 || int(st.Uid) != os.Geteuid() {
			return errors.New("unsafe daemon log")
		}
		if e = file.Truncate(0); e != nil {
			return e
		}
	}
	exe, e := os.Executable()
	if e != nil {
		return e
	}
	cmd := exec.CommandContext(ctx, exe, append([]string{j.Command}, strings.Fields(j.Arguments)...)...)
	cmd.Args[0] = "poudriere"
	cmd.Stdout = file
	cmd.Stderr = file
	cmd.Env = append(os.Environ(), "POUDRIERE_ETC="+etc, "_POUDRIERE_QUEUED=1")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 2 * time.Minute
	return cmd.Run()
}

// Daemon handles the poudriered Unix socket. The event loop owns all queue
// state and runs only one build at a time.
func Daemon(parent context.Context, args []string) (int, error) {
	f, rest, err := parseFlags(args, "fc:p:s:q:")
	if err != nil || len(rest) != 0 {
		return 64, err
	}
	etc := cmp.Or(os.Getenv("POUDRIERE_ETC"), config.DefaultEtc)
	path := cmp.Or(f.get('c'), filepath.Join(etc, "poudriered.conf"))
	cfg, err := readDaemon(path)
	if err != nil {
		return 1, err
	}
	pending := []job{}
	if f.has('q') {
		if pending, err = readPending(f.get('q')); err != nil {
			return 1, err
		}
	}
	if !cfg.foreground && !f.has('f') && !f.has('q') {
		return detach("poudriered", append(args, "-f")...)
	}
	pid := cmp.Or(f.get('p'), cfg.pid, "/var/run/poudriered.pid")
	sock := cmp.Or(f.get('s'), cfg.socket, "/var/run/poudriered.sock")
	lock, err := pidLock(pid, false)
	if err != nil {
		return 1, err
	}
	defer lock.Close()
	defer os.Remove(pid)
	if st, e := os.Lstat(sock); e == nil && st.Mode()&os.ModeSocket != 0 {
		c, e := net.DialTimeout("unix", sock, time.Second)
		if e == nil {
			c.Close()
			return 1, errors.New("queue already running")
		}
		if !errors.Is(e, syscall.ECONNREFUSED) {
			return 1, e
		}
		if e = os.Remove(sock); e != nil {
			return 1, e
		}
	}
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		return 1, err
	}
	defer l.Close()
	if err = os.Chmod(sock, 0666); err != nil {
		return 1, err
	}
	clients := make(chan *queueClient)
	slots := make(chan struct{}, 64)
	failed := make(chan error, 1)
	ctx, cancel := context.WithCancel(parent)
	go func() {
		for {
			c, e := l.AcceptUnix()
			if e != nil {
				failed <- e
				return
			}
			select {
			case slots <- struct{}{}:
				go func() {
					defer func() { <-slots }()
					readClient(ctx, c, clients)
				}()
			default:
				c.Close()
			}
		}
	}()
	reload := make(chan os.Signal, 1)
	signal.Notify(reload, syscall.SIGHUP)
	defer signal.Stop(reload)
	exe, _ := os.Executable()
	original, _ := os.Stat(exe)
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	var running *job
	done := make(chan error, 1)
	defer func() {
		cancel()
		if running != nil {
			<-done
		}
	}()
	for {
		if running == nil && len(pending) > 0 {
			j := pending[0]
			pending = pending[1:]
			running = &j
			logs := cfg.logs
			go func() { done <- j.run(ctx, etc, logs) }()
		}
		select {
		case <-ctx.Done():
			return 0, nil
		case err := <-failed:
			return 1, err
		case err := <-done:
			running = nil
			if err != nil {
				fmt.Fprintln(os.Stderr, err)
			}
		case now := <-tick.C:
			pending = cfg.due(now, pending)
			if running == nil && ctx.Err() == nil && original != nil {
				if e := restartDaemon(exe, original, []string{"-f", "-c", path, "-s", sock, "-p", pid}, pending); e != nil {
					fmt.Fprintln(os.Stderr, e)
				}
			}
		case <-reload:
			if next, e := readDaemon(path); e == nil {
				cfg = next
			} else {
				fmt.Fprintln(os.Stderr, e)
			}
		case client := <-clients:
			conn := client.conn
			req := parseRequest(client.line)
			kind, name, arguments := req.kind, req.name, req.args
			var response any
			msg := func(t, m string) any {
				return struct {
					Type    string `json:"type"`
					Message string `json:"message"`
				}{t, m}
			}
			switch {
			case req.failure != "":
				response = msg("error", req.failure)
			case !cfg.allowed(conn, kind, name, arguments):
				if kind == "command" {
					response = msg("error", "Permission denied")
				} else {
					response = msg("error", "permission denied")
				}
			case kind == "command" && queuedCommand(name):
				pending = append(pending, job{Command: name, Arguments: arguments})
				response = msg("ok", "command queued")
			case kind == "operation" && name == "exit":
				client.resume <- false
				continue
			case kind == "operation" && name == "quit":
				conn.Close()
				return 0, nil
			case kind == "operation" && name == "reload":
				if next, e := readDaemon(path); e == nil {
					cfg = next
					response = msg("ok", "reloaded")
				} else {
					response = msg("error", "failed to reload")
				}
			case kind == "operation" && name == "status":
				state := "idle"
				if running != nil {
					state = "running"
				}
				response = struct {
					State string `json:"state"`
					Data  *job   `json:"data,omitempty"`
				}{state, running}
			case kind == "operation" && name == "list":
				response = pending
			default:
				response = msg("error", "unknown, command not queued")
			}
			conn.SetWriteDeadline(time.Now().Add(3 * time.Second))
			err := json.NewEncoder(conn).Encode(response)
			client.resume <- err == nil && req.keep
		}
	}
}
