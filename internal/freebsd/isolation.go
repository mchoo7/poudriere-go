package freebsd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"poudriere/internal/engine"
)

// A session owns the resources acquired for one invocation of isolated.
// Its lease stays locked through the last cleanup, including error paths.
type jailSession struct {
	p                                   *Pool
	l                                   *Layout
	name, work, root, shared, diskWork  string
	ip, distMode                        string
	memoryRoot, cloneRoot, linux, cache bool
	persistent, uncertain               bool
	owner                               *os.File
	undo                                []jailCleanup
}

type jailCleanup struct {
	resource string
	// Collect successful outputs while the backing storage is still present.
	collect func(context.Context) error
	release func(context.Context) error
}

// isolated creates a fresh root per job. Undo successful steps in reverse
// order. If teardown fails, preserve the root for inspection rather than
// removing a directory that could still contain live mounts.
func (p *Pool) isolated(ctx context.Context, name string, fn func(string) error) (err error) {
	l := p.layout
	work, err := os.MkdirTemp(l.Work, "pdgo-")
	if err != nil {
		return errors.Join(engine.ErrBuilder, err)
	}
	root := filepath.Join(work, "root")
	if l.Task != nil || l.jailHooks != nil {
		l.workerRoot = root
	}
	s := jailSession{p: p, l: l, name: name, work: work, root: root, shared: l.Packages}
	s.memoryRoot = l.Settings.TmpfsFor("all") && l.ExportRoot == ""
	s.cloneRoot = l.Dataset != "" && !s.memoryRoot && l.referenceArchive == ""
	s.cache = l.Settings.CacheDir != "" && l.Task != nil && !l.Query && l.RemoteConfig == nil
	defer func() { err = s.cleanup(ctx, err) }()
	if err = s.prepareRoot(ctx); err != nil {
		return err
	}
	if err = s.configure(); err != nil {
		return err
	}
	if err = s.mountFilesystems(ctx); err != nil {
		return err
	}
	return s.start(ctx, fn)
}

func (s *jailSession) collectPackages(context.Context) error {
	l := s.l
	if l.resident || l.Task == nil || (s.p.Testport && l.Task.Test) {
		return nil
	}
	// Admit only declared outputs after the jail has been removed.
	dest := Repository{dir: s.shared}
	return dest.copyGroup(l.Packages, *l.Task)
}

func (s *jailSession) export(ctx context.Context) error {
	if s.l.ExportRoot == "" {
		return nil
	}
	return s.p.copyTree(ctx, s.root, s.l.ExportRoot)
}

func (s *jailSession) cleanup(ctx context.Context, err error) error {
	if s.owner != nil {
		defer s.owner.Close()
	}
	if s.persistent {
		return err
	}
	if s.uncertain {
		return errors.Join(err, fmt.Errorf("setup interrupted, inspect mounts and jails for %s at %s", s.name, s.work))
	}
	for i := len(s.undo) - 1; i >= 0; i-- {
		step := s.undo[i]
		if err == nil && step.collect != nil {
			err = step.collect(ctx)
		}
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		e := step.release(cleanup)
		cancel()
		if e != nil {
			return errors.Join(err, fmt.Errorf("%w: cleanup %s failed, inspect %s: %w", engine.ErrBuilder, step.resource, s.work, e))
		}
	}
	if !s.cloneRoot && err == nil {
		err = s.export(ctx)
	}
	if err == nil && !s.l.Settings.TmpfsFor("data") {
		err = s.collectPackages(ctx)
	}
	if s.diskWork != "" {
		if e := clearWork(ctx, s.p, s.diskWork); e != nil {
			err = errors.Join(err, e)
		}
	}
	// Base system utilities carry the schg flag. Clear flags on the
	// disposable copy only, after every mount has been removed. -P
	// prevents following links planted inside the jail.
	if !s.cloneRoot || s.l.Task != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		e := s.p.cmd(cleanup, os.Stderr, os.Stderr, "/bin/chflags", "-R", "-P", "0", s.work)
		cancel()
		if e != nil {
			err = errors.Join(err, engine.ErrBuilder, fmt.Errorf("clear file flags in %s: %w", s.work, e))
			return err
		}
	}
	if e := os.RemoveAll(s.work); e != nil {
		err = errors.Join(err, engine.ErrBuilder, e)
	}
	return err
}

func (s *jailSession) setup(ctx context.Context, start []string) error {
	if e := ctx.Err(); e != nil {
		return e
	}
	// Do not interrupt a mount or jail creation between success and tracking.
	setup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
	defer cancel()
	if e := s.p.cmd(setup, os.Stderr, os.Stderr, start[0], start[1:]...); e != nil {
		s.uncertain = setup.Err() != nil
		return fmt.Errorf("%w: %v: %w", engine.ErrBuilder, start, e)
	}
	return nil
}

func (s *jailSession) acquire(ctx context.Context, start, stop []string, collect func(context.Context) error) error {
	if err := s.setup(ctx, start); err != nil {
		return err
	}
	s.undo = append(s.undo, jailCleanup{
		resource: fmt.Sprint(stop), collect: collect,
		release: func(ctx context.Context) error {
			return s.p.cmd(ctx, os.Stderr, os.Stderr, stop[0], stop[1:]...)
		},
	})
	return nil
}

func (s *jailSession) mount(ctx context.Context, dst string, cmd []string, md bool, collect func(context.Context) error) error {
	if err := s.setup(ctx, cmd); err != nil {
		return err
	}
	s.undo = append(s.undo, jailCleanup{
		resource: dst, collect: collect,
		release: func(ctx context.Context) error { return s.p.releaseMount(ctx, dst, md) },
	})
	return nil
}

func (s *jailSession) tmpfs(ctx context.Context, dst string, collect func(context.Context) error) error {
	return s.mount(ctx, dst, append([]string{"/sbin/mount"}, s.l.Settings.TmpfsArgs(dst)...), false, collect)
}

func (s *jailSession) prepareRoot(ctx context.Context) (err error) {
	p, l, root, work := s.p, s.l, s.root, s.work
	if l.Task != nil {
		l.Packages = filepath.Join(work, "packages")
		if err = os.Mkdir(l.Packages, 0755); err != nil {
			return err
		}
		if l.Settings.TmpfsFor("data") {
			if err = s.tmpfs(ctx, l.Packages, s.collectPackages); err != nil {
				return
			}
		}
		if !l.resident {
			if err = p.inputPackages(s.shared, l.Packages, *l.Task); err != nil {
				return err
			}
		}
	}
	if s.memoryRoot || l.referenceArchive != "" {
		if err = os.Mkdir(root, 0755); err != nil {
			return
		}
		if s.memoryRoot {
			if err = s.tmpfs(ctx, root, nil); err != nil {
				return
			}
		}
		if l.referenceArchive != "" {
			err = p.cmd(ctx, io.Discard, os.Stderr, "/usr/bin/tar", "-xpf", l.referenceArchive, "-C", root)
		} else {
			err = CloneContents(ctx, l.Base, root, "")
		}
		if err != nil {
			return errors.Join(engine.ErrBuilder, err)
		}
	} else if l.Dataset != "" {
		tag := filepath.Base(work)
		snap, clone := l.Dataset+"@"+tag, l.Dataset+"-"+tag
		l.workerDataset = clone
		if err = s.acquire(ctx, []string{"/sbin/zfs", "snapshot", snap}, []string{"/sbin/zfs", "destroy", snap}, nil); err != nil {
			return
		}
		if err = s.acquire(ctx, []string{"/sbin/zfs", "clone", "-o", "mountpoint=" + root, "-o", "readonly=off", snap, clone}, []string{"/sbin/zfs", "destroy", clone}, s.export); err != nil {
			return
		}
	} else {
		if err = p.copyTree(ctx, l.Base, root); err != nil {
			return errors.Join(engine.ErrBuilder, err)
		}
	}
	return nil
}

func (s *jailSession) configure() (err error) {
	l, root := s.l, s.root
	var extra []string
	if l.Source != "" {
		extra = append(extra, "usr/src")
	}
	if l.referenceArchive != "" {
		for _, path := range readOnlyPaths(l.Settings) {
			if _, e := os.Lstat(l.Base + path); e == nil {
				extra = append(extra, strings.TrimPrefix(path, "/"))
			}
		}
	}
	if s.cache {
		extra = append(extra, strings.TrimPrefix(cachePath(l.Settings), "/"))
	}
	for _, overlay := range l.Overlays {
		extra = append(extra, strings.TrimPrefix(overlay.target, "/"))
	}
	if l.Settings.ProcFS {
		extra = append(extra, "proc")
	}
	s.linux = l.Settings.Linux && (l.Arch == "amd64" || l.Arch == "i386")
	if s.linux {
		st, e := os.Lstat(filepath.Join(root, "compat"))
		s.linux = e == nil && st.IsDir()
		if s.linux {
			extra = append(extra, "compat/linux/proc")
		}
	}
	if err = prepareDirs(root, extra...); err != nil {
		return errors.Join(engine.ErrBuilder, err)
	}
	if s.cache && l.Settings.CacheStatic != "" {
		if err = installCCache(l.Settings, root); err != nil {
			return
		}
	}
	for _, path := range []string{l.Interpreter, l.Interpreter32} {
		if path == "" {
			continue
		}
		if err = installInterpreter(root, path); err != nil {
			return err
		}
	}
	if err = s.installFiles(); err != nil {
		return err
	}
	return s.network()
}

func (s *jailSession) installFiles() error {
	l, root := s.l, s.root
	if l.ExportRoot != "" || l.RemoteConfig != nil {
		r, e := os.OpenRoot(root)
		if e != nil {
			return e
		}
		e = r.Mkdir("tmp/repos", 0755)
		if e == nil {
			data := l.RemoteConfig
			if data == nil {
				data = []byte("local: { url: \"file:///packages\", enabled: yes }\n")
			}
			e = r.WriteFile("tmp/repos/local.conf", data, 0644)
		}
		r.Close()
		if e != nil {
			return e
		}
	}
	if len(l.RepoFiles) > 0 {
		r, e := os.OpenRoot(root)
		if e != nil {
			return e
		}
		defer r.Close()
		for dst, src := range l.RepoFiles {
			data, e := os.ReadFile(src)
			if e != nil {
				return e
			}
			file, e := r.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0400)
			if e != nil {
				return e
			}
			_, e = file.Write(data)
			if e = errors.Join(e, file.Close()); e != nil {
				return e
			}
		}
	}
	if l.Script != nil {
		r, e := os.OpenRoot(root)
		if e != nil {
			return e
		}
		file, e := r.OpenFile("tmp/script", os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0555)
		r.Close()
		if e != nil {
			return e
		}
		_, e = file.Write(l.Script)
		e = errors.Join(e, file.Close())
		if e != nil {
			return e
		}
	}
	if l.ExportRoot == "" && l.referenceArchive == "" {
		r, e := os.OpenRoot(root)
		if e != nil {
			return errors.Join(engine.ErrBuilder, e)
		}
		e = r.WriteFile("etc/make.conf", l.portMakeConf(), 0644)
		r.Close()
		if e != nil {
			return errors.Join(engine.ErrBuilder, e)
		}
	}
	return nil
}

func (s *jailSession) network() error {
	l, root := s.l, s.root
	s.ip, s.distMode = "disable", "ro"
	if (l.Network || l.Settings.UnrestrictedNetwork && l.Task != nil) && !l.Settings.DenyNetwork {
		s.ip = "inherit"
		if l.RemoteConfig == nil && l.Task == nil {
			s.distMode = "rw"
		}
		if l.ResolvConf != "" && l.ResolvConf != "no" {
			data, e := os.ReadFile(l.ResolvConf)
			if e != nil {
				return e
			}
			r, e := os.OpenRoot(root)
			if e != nil {
				return e
			}
			e = r.WriteFile("etc/resolv.conf", data, 0644)
			r.Close()
			if e != nil {
				return e
			}
		}
	}
	return nil
}

type jailMount struct{ src, dst, mode string }

func (s *jailSession) mountFilesystems(ctx context.Context) (err error) {
	p, l, root := s.p, s.l, s.root
	mode := "rw"
	if l.Query {
		mode = "ro"
	}
	mounts := []jailMount{
		{l.Ports, "/usr/ports", "ro"}, {l.Distfiles, "/distfiles", s.distMode}, {l.Packages, "/packages", mode},
	}
	if l.Source != "" {
		mounts = append(mounts, jailMount{l.Source, "/usr/src", "ro"})
	}
	if l.ExportRoot == "" && l.Manual == "" {
		if l.Settings.Immutable == "schg" && !s.cloneRoot {
			if err = p.protectBase(ctx, root); err != nil {
				return
			}
		}
		for _, path := range readOnlyPaths(l.Settings) {
			if path == "/usr/src" && l.Source != "" {
				continue
			}
			src, dst := l.Base+path, root+path
			if _, e := os.Lstat(src); os.IsNotExist(e) {
				continue
			}
			for _, dir := range []string{src, dst} {
				if real, e := realDir(dir); e != nil || real != dir {
					return fmt.Errorf("unexpected nullfs directory %s", dir)
				}
			}
			mounts = append(mounts, jailMount{src, path, "ro"})
		}
	}
	// Keep per-jail scratch independent of the scheduler and of the
	// read-only ports options mounted in each worker.
	if l.jailHooks != nil || l.Task != nil {
		if l.Settings.TmpfsFor("data") {
			if err = s.tmpfs(ctx, root+"/.p", nil); err != nil {
				return
			}
		}
		if err = prepareDirs(root, ".p/tmp", ".p/var/run"); err != nil {
			return
		}
	}
	if l.jailHooks != nil && l.Settings.TmpfsFor("data") {
		dest := root + "/var/db/ports"
		if err = s.tmpfs(ctx, dest, nil); err != nil {
			return
		}
		if l.Options != "" {
			if err = CloneContents(ctx, l.Options, dest, ""); err != nil {
				return
			}
		}
	} else if l.Options != "" {
		mounts = append(mounts, jailMount{l.Options, "/var/db/ports", "ro"})
	}
	for _, overlay := range l.Overlays {
		mounts = append(mounts, jailMount{overlay.source, overlay.target, "ro"})
	}
	if s.cache {
		mounts = append(mounts, jailMount{l.Settings.CacheDir, cachePath(l.Settings), "rw"})
	}
	if err = s.mountWork(ctx, &mounts); err != nil {
		return err
	}
	for _, m := range mounts {
		dst := root + m.dst
		if err = s.mount(ctx, dst, []string{"/sbin/mount", "-t", "nullfs", "-o", m.mode, m.src, dst}, false, nil); err != nil {
			return
		}
	}
	return s.mountDevices(ctx)
}

func (s *jailSession) mountWork(ctx context.Context, mounts *[]jailMount) (err error) {
	l, root := s.l, s.root
	if l.Task != nil && !l.Query && l.RemoteConfig == nil {
		if matchesBase(l.Settings.TmpfsBlacklist, l.Task.Package) {
			scratch := filepath.Join(l.Settings.TmpfsScratch, filepath.Base(s.work))
			if err = os.Mkdir(scratch, 0755); err != nil {
				return
			}
			s.diskWork = scratch
			*mounts = append(*mounts, jailMount{scratch, "/wrkdirs", "rw"})
		} else if size := l.Settings.MFSSize; size != "" {
			dst := root + "/wrkdirs"
			if err = s.mount(ctx, dst, []string{"/sbin/mdmfs", "-t", "-S", "-o", "async", "-s", size, "md", dst}, true, nil); err != nil {
				return
			}

		} else if !s.memoryRoot && l.Settings.TmpfsFor("wrkdir") {
			if err = s.tmpfs(ctx, root+"/wrkdirs", nil); err != nil {
				return
			}
		}
		if !s.memoryRoot && l.Settings.TmpfsFor("localbase") {
			if err = prepareDirs(root, "usr/local"); err != nil {
				return
			}
			if err = s.tmpfs(ctx, root+"/usr/local", nil); err != nil {
				return
			}
		}
	}
	return nil
}

type deviceMount struct{ kind, src, dir string }

var devices = []deviceMount{
	{"devfs", "devfs", "/dev"},
	{"fdescfs", "fdesc", "/dev/fd"},
	{"procfs", "proc", "/proc"},
	{"linprocfs", "linprocfs", "/compat/linux/proc"},
}

func knownDevice(kind, dir string) bool {
	for _, d := range devices {
		if d.kind == kind && d.dir == dir {
			return true
		}
	}
	return false
}

func (s *jailSession) mountDevices(ctx context.Context) error {
	l := s.l
	for _, fs := range devices {
		switch fs.kind {
		case "fdescfs":
			if !l.Settings.FdescFS {
				continue
			}
		case "procfs":
			if !l.Settings.ProcFS {
				continue
			}
		case "linprocfs":
			if !s.linux {
				continue
			}
		}
		dst := s.root + fs.dir
		if real, e := realDir(dst); e != nil || real != dst {
			return fmt.Errorf("unexpected %s mount target %s", fs.kind, dst)
		}
		if err := s.mount(ctx, dst, []string{"/sbin/mount", "-t", fs.kind, fs.src, dst}, false, nil); err != nil {
			return err
		}
		if fs.kind == "devfs" {
			for _, args := range [][]string{{"ruleset", cmp.Or(l.Settings.DevFS, "4")}, {"rule", "applyset"}} {
				if err := s.setup(ctx, append([]string{"/sbin/devfs", "-m", dst}, args...)); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func (s *jailSession) start(ctx context.Context, fn func(string) error) (err error) {
	p, l, root, name := s.p, s.l, s.root, s.name
	if l.Manual != "" {
		l.mountLink = l.Settings.MasterMount(l.Manual)
	}
	s.owner, err = p.lease(s.work, name)
	if err != nil {
		return errors.Join(engine.ErrBuilder, err)
	}
	hookRoot := root
	if l.mountLink != "" {
		if err = makeMountLink(l.mountLink, root); err != nil {
			return errors.Join(engine.ErrBuilder, err)
		}
		defer func() {
			if !s.persistent {
				err = errors.Join(err, removeMountLink(l.Settings.Data, l.mountLink, root))
			}
		}()
		hookRoot = l.mountLink
	}
	var hook engine.Hook
	if l.jailHooks != nil {
		hook = l.jailHooks(hookRoot)
		if err = hook("jail", 0, "mount", hookRoot); err != nil {
			return
		}
	}
	ip := s.ip
	params := []string{jail, "-c", "persist", "name=" + name, "path=" + root, "host.hostname=" + cmp.Or(l.Settings.Hostname, name)}
	switch {
	case ip == "inherit" && len(l.Settings.IPArgs) > 0:
		params = append(params, l.Settings.IPArgs...)
		params = append(params, l.Settings.JailNetParams...)
	case !l.Settings.DenyNetwork && ip == "disable" && len(l.Settings.LocalIPArgs) > 0:
		params = append(params, l.Settings.LocalIPArgs...)
	default:
		params = append(params, "ip4="+ip, "ip6="+ip)
	}
	params = append(params, l.Settings.JailParams...)
	if l.Release != "" {
		params = append(params, "osrelease="+l.Release)
	}
	if l.RelDate != "" {
		params = append(params, "osreldate="+l.RelDate)
	}
	if err = s.acquire(ctx, params, []string{jail, "-r", name}, nil); err != nil {
		return
	}
	// A clean base.txz does not yet have runtime linker hints. A worker
	// restored from a reference already contains its initialized cache.
	if l.referenceArchive == "" {
		if _, e := os.Stat(root + "/etc/rc.d/ldconfig"); e == nil {
			if err = p.cmd(ctx, io.Discard, os.Stderr, jexec, name, "/usr/sbin/service", "ldconfig", "start"); err != nil {
				return errors.Join(engine.ErrBuilder, fmt.Errorf("initialize runtime linker in %s: %w", name, err))
			}
			_ = p.cmd(ctx, io.Discard, io.Discard, jexec, name, "/usr/sbin/service", "os-release", "start")
		}
	}
	if s.cache && l.Settings.CacheStatic != "" {
		if err = p.cmd(ctx, os.Stderr, os.Stderr, jexec, name, l.Settings.CachePrefix+"/bin/ccache-update-links"); err != nil {
			return
		}
	}
	if hook != nil {
		defer func() {
			if !s.persistent {
				err = errors.Join(err, hook("jail", 0, "stop"))
			}
		}()
		if err = hook("jail", 0, "start"); err != nil {
			return
		}
	}
	err = fn(name)
	s.persistent = err == nil && l.Manual != ""
	return err
}
