package freebsd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"poudriere/internal/engine"
)

// The scheduler lends a numbered builder to only one task at a time. The
// owner goroutine holds the lease, jail and mounts across those tasks. No
// port commands run on that goroutine. This keeps task cancellation separate
// from cleanup of the underlying jail.
type builder struct {
	name              string
	stop              chan struct{}
	done              chan error
	pool              *Pool
	diskWork          bool
	mounts            map[string]string
	snapshot, archive string
	used              bool
}

func (p *Pool) PrepareBuilders(reuse bool) engine.Builders {
	p.builders = make([]*builder, len(p.names))
	p.reuseBuilders = reuse
	return engine.Builders{Snapshot: p.freezeReference, Start: p.startBuilders, Close: p.closeBuilders}
}

func (p *Pool) closeBuilders() error {
	errs := make([]error, len(p.builders))
	var wg sync.WaitGroup
	for i, worker := range p.builders {
		if worker == nil {
			continue
		}
		wg.Go(func() { errs[i] = worker.close() })
	}
	wg.Wait()
	p.builders = nil
	return errors.Join(errs...)
}

func (b *builder) close() error {
	close(b.stop)
	return <-b.done
}

func (p *Pool) openBuilder(ctx context.Context, id int, disk bool) error {
	owner, layout := *p, *p.layout
	// A prestarted slot has private staging and scratch space like a
	// regular worker, but takes no package inputs until dispatch.
	if layout.Task == nil {
		layout.Task = &engine.Task{}
	}
	layout.resident = true
	layout.mountLink = p.builderMount(id)
	owner.layout = &layout
	owner.builders = nil
	b := &builder{name: fmt.Sprintf("%s-job-%02d", p.Selectors.Master(), id), pool: &owner, diskWork: disk, stop: make(chan struct{}), done: make(chan error, 1)}
	if err := b.start(ctx, id); err != nil {
		return errors.Join(engine.ErrBuilder, err)
	}
	p.builders[id-1] = b
	return nil
}

func (p *Pool) builderMount(id int) string {
	if p.Interactive == 2 {
		return ""
	}
	dir := filepath.Dir(p.layout.Settings.MasterMount(p.Selectors.Master()))
	return filepath.Join(dir, fmt.Sprintf("%02d", id))
}

func (p *Pool) withBuilder(ctx context.Context, id int, fn func(string) error) error {
	l := p.layout
	if l == nil || len(p.builders) == 0 {
		return p.withJail(ctx, id, fn)
	}
	// Recreate a slot whenever per-port privileges or backing stores change.
	// A network-enabled jail must never carry over to a restricted package.
	transient := l.Manual != "" || l.NoCache && len(l.Task.Distfiles) != 0
	b := p.builders[id-1]
	disk := matchesBase(l.Settings.TmpfsBlacklist, l.Task.Package)
	if b != nil && (transient || b.diskWork != disk || b.pool.layout.Network != l.Network || b.pool.layout.Distfiles != l.Distfiles) {
		p.builders[id-1] = nil
		if err := b.close(); err != nil {
			return errors.Join(engine.ErrBuilder, err)
		}
		b = nil
	}
	if transient {
		return p.withJail(ctx, id, fn)
	}
	if b == nil {
		if err := p.openBuilder(ctx, id, disk); err != nil {
			return err
		}
		b = p.builders[id-1]
	}
	shared := l.Packages
	l.Packages = b.pool.layout.Packages
	l.workerRoot = b.pool.layout.workerRoot
	if b.used {
		if err := b.reset(ctx); err != nil {
			return errors.Join(engine.ErrBuilder, err)
		}
	}
	b.used = true
	if err := p.inputPackages(shared, l.Packages, *l.Task); err != nil {
		return errors.Join(engine.ErrBuilder, err)
	}
	if err := fn(b.name); err != nil {
		return err
	}
	// Successful output must be quiescent before host code copies it.
	if err := b.quiet(ctx); err != nil {
		return errors.Join(engine.ErrBuilder, err)
	}
	if !p.Testport || !l.Task.Test {
		dest := Repository{dir: shared}
		if err := dest.copyGroup(l.Packages, *l.Task); err != nil {
			return errors.Join(engine.ErrBuilder, err)
		}
	}
	return nil
}

func (b *builder) start(ctx context.Context, id int) error {
	ready := make(chan struct{})
	p := b.pool
	go func() {
		b.done <- p.isolated(ctx, b.name, func(string) error {
			return p.runBuilder(id, p.layout.workerRoot, func() (err error) {
				if p.reuseBuilders {
					if err = b.checkpoint(ctx); err != nil {
						return err
					}
				}
				if b.snapshot != "" {
					defer func() {
						cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
						defer cancel()
						err = errors.Join(err, p.cmd(cleanup, os.Stderr, os.Stderr, "/sbin/zfs", "destroy", b.snapshot))
					}()
				}
				close(ready)
				<-b.stop
				return nil
			})
		})
	}()
	select {
	case <-ready:
		return nil
	case err := <-b.done:
		return err
	}
}

// Refuse to reset a root or trust its archives while a background process
// could still be modifying them. The ordinary jail teardown kills stragglers.
func (b *builder) quiet(ctx context.Context) error {
	var out bytes.Buffer
	if err := b.pool.cmd(ctx, &out, os.Stderr, jls, "-j", b.name, "jid", "path"); err != nil {
		return err
	}
	identity := strings.Fields(out.String())
	if len(identity) != 2 || identity[1] != b.pool.layout.workerRoot {
		return errors.New("builder jail identity changed")
	}
	out.Reset()
	if err := b.pool.cmd(ctx, &out, os.Stderr, "/bin/ps", "-ax", "-o", "jid="); err != nil {
		return err
	}
	if slices.Contains(strings.Fields(out.String()), identity[0]) {
		return fmt.Errorf("builder %s still has running processes", b.name)
	}
	return nil
}

// Keep track of the mount boundaries before executing any port code.
// Never trust a new mount point when cleaning a worker between packages.
func (b *builder) mountTable(ctx context.Context) (map[string]string, error) {
	root := b.pool.layout.workerRoot
	var out bytes.Buffer
	if err := b.pool.cmd(ctx, &out, os.Stderr, "/sbin/mount", "-p"); err != nil {
		return nil, err
	}
	mounts := map[string]string{}
	for line := range strings.Lines(out.String()) {
		f := strings.Fields(line)
		if len(f) >= 3 && strings.HasPrefix(f[1], b.pool.layout.Packages+"/") {
			return nil, fmt.Errorf("unexpected mount inside package directory: %s", f[1])
		}
		if len(f) < 3 || !strings.HasPrefix(f[1], root+"/") {
			continue
		}
		if _, ok := mounts[f[1]]; ok {
			return nil, fmt.Errorf("stacked mount at %s", f[1])
		}
		if real, e := realDir(f[1]); e != nil || real != f[1] {
			return nil, fmt.Errorf("unexpected mounted directory %s", f[1])
		}
		mounts[f[1]] = f[0] + " " + f[2]
	}
	for _, path := range []string{"/dev", "/distfiles", "/packages", "/usr/ports"} {
		if mounts[root+path] == "" {
			return nil, fmt.Errorf("missing worker mount %s", path)
		}
	}
	return mounts, nil
}

func (b *builder) checkpoint(ctx context.Context) error {
	l := b.pool.layout
	root := l.workerRoot
	mounts, err := b.mountTable(ctx)
	if err != nil {
		return err
	}
	b.mounts = mounts
	if l.workerDataset != "" {
		b.snapshot = l.workerDataset + "@prepkg"
		return b.pool.cmd(ctx, os.Stderr, os.Stderr, "/sbin/zfs", "snapshot", b.snapshot)
	}
	// The host creates and consumes this archive. It lives outside the
	// jail and contains only the baseline, never package-produced paths.
	b.archive = filepath.Join(filepath.Dir(root), "prepkg.tar")
	args := []string{"-cf", b.archive, "--one-file-system"}
	for path := range mounts {
		args = append(args, "--exclude=."+strings.TrimPrefix(path, root))
	}
	args = append(args, "-C", root, ".")
	return b.pool.cmd(ctx, io.Discard, os.Stderr, "/usr/bin/tar", args...)
}

func (b *builder) reset(ctx context.Context) error {
	if err := b.quiet(ctx); err != nil {
		return err
	}
	l := b.pool.layout
	mounts, err := b.mountTable(ctx)
	if err != nil {
		return err
	}
	if len(mounts) != len(b.mounts) {
		return errors.New("builder mounts changed")
	}
	for path, src := range mounts {
		if b.mounts[path] != src {
			return fmt.Errorf("builder mount changed at %s", path)
		}
	}
	// Nullfs package staging, tmpfs and mdmfs are outside a ZFS rollback.
	if err := b.clear(ctx, l.Packages); err != nil {
		return err
	}
	for _, dir := range []string{"/wrkdirs", "/usr/local", "/.p"} {
		path := l.workerRoot + dir
		src := mounts[path]
		scratch := filepath.Join(l.Settings.TmpfsScratch, filepath.Base(filepath.Dir(l.workerRoot)))
		private := strings.HasSuffix(src, " tmpfs") ||
			dir == "/wrkdirs" && (b.diskWork && src == scratch+" nullfs" ||
				l.Settings.MFSSize != "" && strings.HasPrefix(src, "/dev/md") && strings.HasSuffix(src, " ufs"))
		if private {
			if err := b.clear(ctx, path); err != nil {
				return err
			}
			if dir == "/.p" {
				for _, sub := range []string{"tmp", "var/run"} {
					if err := os.MkdirAll(filepath.Join(path, sub), 0755); err != nil {
						return err
					}
				}
			}
		}
	}
	if b.snapshot != "" {
		return b.pool.cmd(ctx, os.Stderr, os.Stderr, "/sbin/zfs", "rollback", b.snapshot)
	}
	if err := b.clear(ctx, l.workerRoot); err != nil {
		return err
	}
	return b.pool.cmd(ctx, io.Discard, os.Stderr, "/usr/bin/tar", "-xpf", b.archive, "-C", l.workerRoot)
}

// Remove private contents only. Keep every mount and each of its ancestors
// in place. Lstat and RemoveAll never traverse a package-created symlink.
func (b *builder) clear(ctx context.Context, dir string) error {
	if actual, err := realDir(dir); err != nil || actual != dir {
		return fmt.Errorf("unexpected worker directory %s", dir)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return err
	}
	var remove []string
	for _, entry := range entries {
		path := filepath.Join(dir, entry.Name())
		if b.mounts[path] != "" {
			continue
		}
		parent := false
		for mount := range b.mounts {
			if strings.HasPrefix(mount, path+"/") {
				parent = true
				break
			}
		}
		if parent {
			if err = b.clear(ctx, path); err != nil {
				return err
			}
		} else {
			remove = append(remove, path)
		}
	}
	if len(remove) > 0 {
		for chunk := range slices.Chunk(remove, 128) {
			if err = b.pool.cmd(ctx, os.Stderr, os.Stderr, "/bin/chflags", append([]string{"-R", "-P", "0"}, chunk...)...); err != nil {
				return err
			}
		}
	}
	for _, path := range remove {
		if err = os.RemoveAll(path); err != nil {
			return err
		}
	}
	return nil
}
