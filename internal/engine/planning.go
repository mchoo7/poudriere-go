package engine

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/storage"
)

type planning struct {
	id       int64
	attached bool
}

func lockBuild(parent *os.Root, master string) (*os.File, error) {
	lock, err := parent.OpenFile(".build.lock", os.O_CREATE|os.O_RDWR|syscall.O_NOFOLLOW, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("lock %s: %w", master, err)
	}
	return lock, nil
}

// BeginPlanning makes metadata discovery visible before the first make -V.
// An existing log tree stays untouched until its plan has been validated.
// The returned function releases the build lock after Execute or an early exit.
func (c *Run) BeginPlanning() (func(context.Context, error) error, error) {
	master := c.Jail + "-" + c.Tree
	if c.Set != "" {
		master += "-" + c.Set
	}
	if !build.Valid(master) || !build.Valid(c.Name) || c.Name == "latest" || c.Name == "latest-done" || c.Root == "" || c.planning != nil {
		return nil, errors.New("invalid build identity")
	}
	path := filepath.Join(c.Root, master)
	if err := os.MkdirAll(path, 0755); err != nil {
		return nil, err
	}
	parent, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	defer parent.Close()
	lock, err := lockBuild(parent, master)
	if err != nil {
		return nil, err
	}
	keep := false
	defer func() {
		if !keep {
			lock.Close()
		}
	}()
	if err = newBuild(parent, c.Name); errors.Is(err, os.ErrExist) {
		return func(context.Context, error) error { return nil }, nil
	} else if err != nil {
		return nil, err
	}
	root, err := parent.OpenRoot(c.Name)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	data, err := root.ReadFile(pendingMarker)
	if err != nil {
		return nil, err
	}
	if c.Started.IsZero() {
		c.Started = time.Now()
	}
	db, err := storage.Open(c.Root, master, true)
	if err != nil {
		return nil, err
	}
	defer func() {
		if !keep {
			db.Close()
		}
	}()
	if err = build.ReconcileCleanup(db, parent); err != nil {
		return nil, err
	}
	r, _, err := db.Start(storage.Plan{Inputs: c.Inputs, Fresh: true, Name: c.Name, Token: strings.TrimSpace(string(data)), Jail: c.Jail, Tree: c.Tree, Set: c.Set, Hash: storage.Unresolved, Started: c.Started.Unix(), Workers: c.Workers, Dry: c.Dry}, nil)
	if err != nil {
		return nil, err
	}
	if err = root.Rename(pendingMarker, storage.Marker); err != nil {
		return nil, err
	}
	if err = repairProjection(db, root, master, c.Name, r.Token); err != nil {
		return nil, err
	}
	if err = r.Transition("planning", "gathering_ports:", 0); err != nil {
		return nil, err
	}
	j := journal{r: root, session: r}
	if err = j.put("status", "gathering_ports:"); err != nil {
		return nil, err
	}
	if err = point(parent, "latest", c.Name); err != nil {
		return nil, err
	}
	c.planning = &planning{id: r.ID}
	keep = true
	return func(ctx context.Context, cause error) error {
		defer lock.Close()
		defer db.Close()
		attached := c.planning.attached
		c.planning = nil
		if attached {
			return nil
		}
		state, status, reason := "crashed", "stopped:crashed:", "planning ended before execution"
		if ctx.Err() != nil {
			state, status, reason = "interrupted", "stopped:sigterm:", context.Cause(ctx).Error()
		} else if cause != nil {
			reason = cause.Error()
		}
		if err := r.Finish(state, status, reason, time.Now().Unix()); err != nil {
			return err
		}
		parent, err := os.OpenRoot(path)
		if err != nil {
			return err
		}
		defer parent.Close()
		return c.recoverBuild(parent, master, c.Name, true)
	}, nil
}
