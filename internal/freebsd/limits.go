package freebsd

import (
	"context"
	"fmt"
	"io"
	"time"
)

type progressLog struct {
	io.Writer
	idle     *time.Timer
	interval time.Duration
}

func (l *progressLog) Write(b []byte) (int, error) {
	n, err := l.Writer.Write(b)
	if n > 0 {
		l.idle.Reset(l.interval)
	}
	return n, err
}

// Apply the wall clock and no-output deadlines per make invocation.
// Teardown runs outside this child context even when the port times out.
func (p *Pool) phase(ctx context.Context, name, origin string, out io.Writer, args []string) error {
	phase := args[len(args)-1]
	return p.boundedPhase(ctx, phase, out, func(ctx context.Context, w io.Writer) error {
		// common.sh runs only these phases under setsid -w. Give jexec
		// its own session and wait for its exit status directly.
		switch phase {
		case "configure", "build", "test":
			worker := *p
			worker.cmd = p.sessionCmd
			return worker.make(ctx, name, origin, w, w, args...)
		default:
			return p.make(ctx, name, origin, w, w, args...)
		}
	})
}

func (p *Pool) boundedPhase(ctx context.Context, phase string, out io.Writer, run func(context.Context, io.Writer) error) error {
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	n := p.Limits.Execution
	if limit, ok := p.Limits.PhaseSeconds[phase]; ok {
		n = limit
	}
	if n > 0 {
		deadline := time.AfterFunc(time.Duration(n)*time.Second, func() { cancel(fmt.Errorf("MAX_EXECUTION_TIME exceeded (%ds)", n)) })
		defer deadline.Stop()
	}
	if n := p.Limits.NoHang; n > 0 {
		interval := time.Duration(n) * time.Second
		idle := time.AfterFunc(interval, func() { cancel(fmt.Errorf("NOHANG_TIME exceeded (%ds)", n)) })
		defer idle.Stop()
		out = &progressLog{out, idle, interval}
	}
	err := run(ctx, out)
	if cause := context.Cause(ctx); cause != nil {
		return cause
	}
	return err
}

// Only dependencies, user administration and the install test need root.
// The package directory is private to this worker, never the live repository.
func (p *Pool) prepareUser(ctx context.Context, name string, out io.Writer) error {
	l := p.Limits
	run := func(args ...string) error { return p.cmd(ctx, out, out, jexec, append([]string{name}, args...)...) }
	exists := func(args ...string) bool {
		return p.cmd(ctx, io.Discard, io.Discard, jexec, append([]string{name}, args...)...) == nil
	}
	if !exists("/usr/sbin/pw", "groupshow", "-n", l.Group) {
		if err := run("/usr/sbin/pw", "groupadd", "-n", l.Group, "-g", l.GID); err != nil {
			return err
		}
	}
	if !exists("/usr/bin/id", "-u", l.User) {
		if err := run("/usr/sbin/pw", "useradd", "-n", l.User, "-u", l.UID, "-g", l.Group, "-d", "/wrkdirs", "-s", "/bin/sh"); err != nil {
			return err
		}
	}
	if p.layout != nil {
		c := p.layout.Settings
		if c.CacheDir != "" && c.CacheGID != "" && c.CacheGID != l.GID {
			if !exists("/usr/sbin/pw", "groupshow", "-n", c.CacheGroup) {
				if err := run("/usr/sbin/pw", "groupadd", "-n", c.CacheGroup, "-g", c.CacheGID); err != nil {
					return err
				}
			}
			members := l.User
			if l.User != "root" {
				members += ",root"
			}
			if err := run("/usr/sbin/pw", "groupmod", "-n", c.CacheGroup, "-m", members); err != nil {
				return err
			}
		}
	}
	return run("/usr/sbin/chown", "-R", "-P", l.User+":"+l.Group, "/wrkdirs", "/packages")
}
