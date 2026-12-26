package freebsd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"

	"poudriere/internal/engine"
)

// A reference jail stays available to hooks through publication. Use it for
// metadata queries as well. Build jails have independent writable roots.
type JailHooks func(root string) engine.Hook

func (p *Pool) WithReference(ctx context.Context, hooks JailHooks, run func() error) error {
	if p.layout == nil || hooks == nil {
		return run()
	}
	ref, l := *p, *p.layout
	ref.names = []string{fmt.Sprintf("pdgo_%d_00", os.Getpid())}
	ref.layout = &l
	if p.Interactive != 2 {
		l.mountLink = l.Settings.MasterMount(p.Selectors.Master())
		ref.names[0] = p.Selectors.Master()
	}
	l.Query = true
	l.jailHooks = hooks
	return ref.withJail(ctx, 1, func(jail string) error {
		p.reference = jail
		if l.Settings.TmpfsFor("data") {
			original := p.layout.Options
			p.layout.Options = filepath.Join(l.workerRoot, "var/db/ports")
			defer func() { p.layout.Options = original }()
		}
		defer func() { p.reference = ""; p.freezeReference = nil; p.layout.referenceArchive = "" }()
		// Hooks may still change the reference between metadata gathering
		// and start_builders. In that case run all port queries in a
		// separate copy so that an untrusted Makefile cannot seed workers.
		late := p.hasHook("gather_port_vars", "compute_deps", "generate_queue", "delete_old_pkgs", "start_builders")
		if l.Script == nil && (late || p.hasHook("jail")) {
			freeze := func(ctx context.Context) error {
				snapshot := filepath.Join(filepath.Dir(l.workerRoot), "reference.tar")
				args := []string{"-cf", snapshot, "--one-file-system"}
				// Nullfs can report the same device as the root filesystem.
				// Omit every live mount explicitly, including devfs.
				exclude := []string{"/.p", "/dev", "/proc", "/compat/linux/proc", "/usr/ports", "/packages", "/distfiles"}
				if l.Source != "" {
					exclude = append(exclude, "/usr/src")
				}
				if l.Options != "" || l.Settings.TmpfsFor("data") {
					exclude = append(exclude, "/var/db/ports")
				}
				for _, tree := range l.Overlays {
					exclude = append(exclude, tree.target)
				}
				for _, path := range exclude {
					args = append(args, "--exclude=."+path)
				}
				for _, path := range readOnlyPaths(l.Settings) {
					args = append(args, "--exclude=."+path)
				}
				if err := p.cmd(ctx, io.Discard, os.Stderr, "/usr/bin/tar", append(args, "-C", l.workerRoot, ".")...); err != nil {
					return errors.Join(engine.ErrBuilder, fmt.Errorf("snapshot jail hook changes: %w", err))
				}
				p.layout.referenceArchive = snapshot
				return nil
			}
			if late {
				p.freezeReference = freeze
			} else if err := freeze(ctx); err != nil {
				return err
			}
		}
		return run()
	})
}

func (p *Pool) withPlanner(ctx context.Context, fn func(string) error) error {
	if p.freezeReference != nil {
		if err := p.freezeReference(ctx); err != nil {
			return err
		}
		return p.withJail(ctx, 1, fn)
	}
	if p.reference != "" {
		return fn(p.reference)
	}
	return p.withJail(ctx, 1, fn)
}

func (p *Pool) runBuilder(id int, root string, fn func() error) (err error) {
	job := fmt.Sprintf("%02d", id)
	if p.layout.mountLink != "" && p.layout.resident {
		root = p.layout.mountLink
	}
	if e := p.Hook.Call("builder", id, "start", job, root); e != nil {
		return errors.Join(engine.ErrBuilder, e)
	}
	defer func() {
		if e := p.Hook.Call("builder", id, "stop", job, root); e != nil {
			err = errors.Join(err, engine.ErrBuilder, e)
		}
	}()
	return fn()
}

// Open the numbered jails between the two start_builders events when
// hooks can observe them. Otherwise defer provisioning to the first job.
func (p *Pool) StartBuilders(ctx context.Context, count int) error {
	if p.freezeReference != nil {
		if err := p.freezeReference(ctx); err != nil {
			return err
		}
	}
	if len(p.builders) == 0 || !p.hasHook("builder", "start_builders", "build_queue") {
		return nil
	}
	errs := make([]error, min(count, len(p.builders)))
	var wg sync.WaitGroup
	for i := range errs {
		wg.Go(func() {
			errs[i] = p.openBuilder(ctx, i+1, matchesBase(p.layout.Settings.TmpfsBlacklist, ""))
		})
	}
	wg.Wait()
	return errors.Join(errs...)
}

func (p *Pool) hasHook(names ...string) bool {
	dir := filepath.Join(p.layout.Settings.Registry, "hooks")
	exists := func(dir string) bool {
		for _, name := range names {
			if st, err := os.Stat(filepath.Join(dir, name+".sh")); err == nil && st.Mode().IsRegular() {
				return true
			}
		}
		return false
	}
	if exists(dir) {
		return true
	}
	dir = filepath.Join(dir, "plugins")
	plugins, _ := os.ReadDir(dir)
	for _, plugin := range plugins {
		if plugin.IsDir() && exists(filepath.Join(dir, plugin.Name())) {
			return true
		}
	}
	return false
}
