package freebsd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/config"
	"poudriere/internal/engine"
)

// Layout describes the registered inputs and private working directories for a build.
type Layout struct {
	Source                                                   string
	jailHooks                                                JailHooks
	workerRoot, referenceArchive                             string
	resident                                                 bool
	workerDataset, mountLink                                 string
	Arch, Interpreter, Interpreter32                         string
	RemoteConfig                                             []byte
	Task                                                     *engine.Task
	Settings                                                 config.Settings
	RepoFiles                                                map[string]string
	Network, NoCache                                         bool
	ResolvConf                                               string
	Release, RelDate, JailVersion                            string
	Manual, ExportRoot                                       string
	Script                                                   []byte
	Overlays                                                 []tree
	Moved                                                    map[string]string
	Query                                                    bool
	Base, Ports, Work, Packages, Distfiles, Dataset, Options string
	MakeConf                                                 []byte
}

var dataset = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9_./:-]*$`)

func registered(path string) (string, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	value := strings.TrimSpace(string(b))
	if !filepath.IsAbs(value) {
		return "", fmt.Errorf("%s must contain an absolute path", path)
	}
	return realDir(value)
}

func realDir(path string) (string, error) {
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		return "", err
	}
	fi, err := os.Stat(resolved)
	if err != nil || !fi.IsDir() || !filepath.IsAbs(resolved) || resolved == "/" {
		return "", fmt.Errorf("invalid directory %q", path)
	}
	return resolved, nil
}

// PinRegistration prevents a simultaneous update, rename or removal while a
// worker is using the template. Recheck identity after acquiring the lock.
func PinRegistration(path string) (*os.File, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_SH|syscall.LOCK_NB); err != nil {
		f.Close()
		return nil, fmt.Errorf("%s is being modified: %w", path, err)
	}
	a, err := f.Stat()
	b, e := os.Lstat(path)
	if err != nil || e != nil || !b.IsDir() || !os.SameFile(a, b) {
		f.Close()
		return nil, fmt.Errorf("registration changed: %s", path)
	}
	return f, nil
}

func (p *Pool) pin(path string) error {
	f, e := PinRegistration(path)
	if e == nil {
		p.registrations = append(p.registrations, f)
	}
	return e
}

func (p *Pool) Close() {
	for _, f := range p.registrations {
		f.Close()
	}
	p.registrations = nil
}

func RegisteredPool(o config.Options, c config.Settings, n int) (*Pool, error) {
	if !build.Valid(o.Jail) || !build.Valid(o.Tree) || o.Set != "" && !build.Valid(o.Set) || n < 1 {
		return nil, errors.New("invalid builder options")
	}
	names := make([]string, n)
	for i := range names {
		names[i] = fmt.Sprintf("pdgo_%d_%02d", os.Getpid(), i+1)
	}
	pool, err := NewPool(names)
	if err != nil {
		return nil, err
	}
	if os.Geteuid() != 0 {
		return nil, errors.New("creating disposable jails requires root")
	}
	jailDir := filepath.Join(c.Registry, "jails", o.Jail)
	defer func() {
		if pool.layout == nil {
			pool.Close()
		}
	}()
	for _, path := range []string{jailDir, filepath.Join(c.Registry, "ports", o.Tree)} {
		if err = pool.pin(path); err != nil {
			return nil, err
		}
	}
	pool.Selectors = o
	l := &Layout{Settings: c}
	if data, e := os.ReadFile(filepath.Join(jailDir, "version")); e == nil {
		l.JailVersion = strings.TrimSpace(string(data))
	} else if !os.IsNotExist(e) {
		return nil, e
	}
	if l.Base, err = registered(filepath.Join(jailDir, "mnt")); err != nil {
		return nil, err
	}
	if _, e := os.Lstat(filepath.Join(jailDir, "srcpath")); e == nil {
		if l.Source, err = registered(filepath.Join(jailDir, "srcpath")); err != nil {
			return nil, err
		}
	} else if !os.IsNotExist(e) {
		return nil, e
	} else if st, e := os.Lstat(l.Base + "/usr/src"); e == nil && st.IsDir() {
		l.Source = l.Base + "/usr/src"
	}
	if l.Ports, err = PortsDir(c.Registry, o.Tree); err != nil {
		return nil, err
	}
	for _, file := range []string{l.Base + "/usr/bin/make", l.Ports + "/Mk/bsd.port.mk"} {
		if _, err = os.Stat(file); err != nil {
			return nil, err
		}
	}
	if data, e := os.ReadFile(l.Base + "/bin/freebsd-version"); e == nil {
		if m := regexp.MustCompile(`(?m)^USERLAND_VERSION="([0-9A-Za-z.+_-]+)"`).FindSubmatch(data); m != nil {
			l.Release = string(m[1])
		}
	}
	if data, e := os.ReadFile(l.Base + "/usr/include/sys/param.h"); e == nil {
		if m := regexp.MustCompile(`(?m)^#define[[:blank:]]+__FreeBSD_version[[:blank:]]+([0-9]+)`).FindSubmatch(data); m != nil {
			l.RelDate = string(m[1])
		}
	}
	if arch, e := os.ReadFile(filepath.Join(jailDir, "arch")); e == nil {
		l.Arch = strings.TrimSpace(string(arch))
		if !treeName.MatchString(l.Arch) {
			return nil, errors.New("invalid registered architecture")
		}
		if Emulated(l.Arch) {
			l.Interpreter, err = emulator(c.Binmisc, l.Arch)
			if err != nil {
				return nil, err
			}
			l.Interpreter32 = compatInterpreter(c.Binmisc, l.Arch, l.Base)
			c.Limits.Execution = c.QemuExecution
			c.Limits.NoHang = c.QemuNoHang
		}
	}
	pool.Limits = c.Limits
	if err = validateBasePaths(readOnlyPaths(c)); err != nil {
		return nil, err
	}
	if len(c.TmpfsBlacklist) > 0 {
		if !filepath.IsAbs(c.TmpfsScratch) || c.TmpfsScratch == "/" || filepath.Clean(c.TmpfsScratch) != c.TmpfsScratch {
			return nil, errors.New("TMPFS_BLACKLIST requires an absolute TMPFS_BLACKLIST_TMPDIR")
		}
		if err = os.MkdirAll(c.TmpfsScratch, 0700); err != nil {
			return nil, err
		}
		if dir, e := realDir(c.TmpfsScratch); e != nil || dir != c.TmpfsScratch {
			return nil, errors.New("invalid TMPFS_BLACKLIST_TMPDIR")
		}
	}
	if c.CacheDir != "" {
		if c.CacheDir, err = realDir(c.CacheDir); err != nil {
			return nil, err
		}
		if !filepath.IsAbs(c.CachePrefix) || filepath.Clean(c.CachePrefix) != c.CachePrefix || !treeName.MatchString(strings.TrimPrefix(c.CachePrefix, "/")) {
			return nil, errors.New("invalid CCACHE_JAIL_PREFIX")
		}
		if err = validateCCache(c); err != nil {
			return nil, err
		}
		l.Settings.CacheDir = c.CacheDir
	}
	if _, err = strconv.ParseUint(c.DevFS, 10, 16); err != nil {
		return nil, fmt.Errorf("invalid DEVFS_RULESET %q", c.DevFS)
	}
	if !c.NoZFS {
		b, e := os.ReadFile(filepath.Join(jailDir, "fs"))
		if e != nil && !os.IsNotExist(e) {
			return nil, e
		}
		l.Dataset = strings.TrimSpace(string(b))
		if l.Dataset == "none" {
			l.Dataset = ""
		}
		if l.Dataset != "" && (!dataset.MatchString(l.Dataset) || filepath.Clean(l.Dataset) != l.Dataset || !strings.Contains(l.Dataset, "/")) {
			return nil, errors.New("invalid jail dataset")
		}
	}
	l.ResolvConf = c.ResolvConf
	if c.Distfiles != "" && c.Distfiles != "no" {
		if st, e := os.Stat(c.Distfiles); e != nil || !st.IsDir() {
			return nil, errors.New("DISTFILES_CACHE directory does not exist. (cf.  poudriere.conf)")
		}
	}
	if c.Distfiles == "no" {
		l.NoCache = true
		c.Distfiles = filepath.Join(c.Data, ".empty-distfiles")
	}
	if c.Distfiles == "" {
		c.Distfiles = filepath.Join(l.Ports, "distfiles")
	}
	for _, dir := range []string{c.Data, c.Distfiles} {
		if err = os.MkdirAll(dir, 0755); err != nil {
			return nil, err
		}
	}
	if l.Distfiles, err = realDir(c.Distfiles); err != nil {
		return nil, err
	}
	data, err := realDir(c.Data)
	if err != nil {
		return nil, err
	}
	if data == l.Base || strings.HasPrefix(data, l.Base+"/") {
		return nil, errors.New("build data is inside the jail template")
	}
	l.Work = filepath.Join(data, ".go-builders")
	l.Packages = c.PackageDir(o.Master())
	prefixes := append([]string{""}, o.Prefixes()...)
	if l.Interpreter != "" {
		prefixes = append(prefixes, "qemu-")
	}
	for _, prefix := range prefixes {
		data, e := os.ReadFile(filepath.Join(c.Registry, prefix+"blacklist"))
		if e != nil && !os.IsNotExist(e) {
			return nil, e
		}
		for line := range strings.Lines(string(data)) {
			line, _, _ = strings.Cut(line, "#")
			l.Settings.Blacklist = append(l.Settings.Blacklist, strings.Fields(line)...)
		}
	}
	if l.MakeConf, l.Options, err = o.PortSettings(c.Registry); err != nil {
		return nil, err
	}
	if l.Options != "" {
		if l.Options, err = realDir(l.Options); err != nil {
			return nil, err
		}
	}
	for _, path := range []string{l.Work, l.Packages} {
		if err = os.MkdirAll(path, 0755); err != nil {
			return nil, err
		}
		if checked, e := realDir(path); e != nil || checked != path {
			return nil, fmt.Errorf("unexpected scratch path %s", path)
		}
	}
	pool.layout = l
	return pool, nil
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
	shared := l.Packages
	memoryRoot := l.Settings.TmpfsFor("all") && l.ExportRoot == ""
	cloneRoot := l.Dataset != "" && !memoryRoot && l.referenceArchive == ""
	var diskWork, mdWork string
	collect := func() error {
		if l.resident || l.Task == nil || (p.Testport && l.Task.Test) {
			return nil
		}
		// Admit only declared outputs after the jail has been removed.
		dest := Repository{dir: shared}
		return dest.copyGroup(l.Packages, *l.Task)
	}
	var owner *os.File
	defer func() {
		if owner != nil {
			owner.Close()
		}
	}()
	var undo [][]string
	persistent := false
	uncertain := false
	defer func() {
		if persistent {
			return
		}
		if uncertain {
			err = errors.Join(err, fmt.Errorf("setup interrupted, inspect mounts and jails for %s at %s", name, work))
			return
		}
		for i := len(undo) - 1; i >= 0; i-- {
			step := undo[i]
			if step[0] == "/sbin/zfs" && i == 1 && l.ExportRoot != "" && err == nil {
				err = p.copyTree(ctx, root, l.ExportRoot)
			}
			if step[0] == "/sbin/umount" {
				if step[1] == l.Packages && err == nil {
					err = collect()
				}
				if real, e := filepath.EvalSymlinks(step[1]); e != nil || real != step[1] {
					err = errors.Join(err, engine.ErrBuilder, fmt.Errorf("mount path changed, inspect %s", work))
					return
				}
			}
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			var e error
			if step[0] == "/sbin/umount" && step[1] == mdWork {
				e = p.unmountMFS(cleanup, mdWork)
			} else if step[0] == "/sbin/umount" {
				e = p.unmount(cleanup, step[1])
			} else {
				e = p.cmd(cleanup, os.Stderr, os.Stderr, step[0], step[1:]...)
			}
			cancel()
			if e != nil {
				err = errors.Join(err, fmt.Errorf("%w: cleanup %v failed, inspect %s: %w", engine.ErrBuilder, step, work, e))
				return
			}
		}
		if !cloneRoot && l.ExportRoot != "" && err == nil {
			err = p.copyTree(ctx, root, l.ExportRoot)
		}
		if err == nil && !l.Settings.TmpfsFor("data") {
			err = collect()
		}
		if diskWork != "" {
			if e := clearWork(ctx, p, diskWork); e != nil {
				err = errors.Join(err, e)
			}
		}
		// Base system utilities carry the schg flag. Clear flags on the
		// disposable copy only, after every mount has been removed. -P
		// prevents following links planted inside the jail.
		if !cloneRoot || l.Task != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			e := p.cmd(cleanup, os.Stderr, os.Stderr, "/bin/chflags", "-R", "-P", "0", work)
			cancel()
			if e != nil {
				err = errors.Join(err, engine.ErrBuilder, fmt.Errorf("clear file flags in %s: %w", work, e))
				return
			}
		}
		if e := os.RemoveAll(work); e != nil {
			err = errors.Join(err, engine.ErrBuilder, e)
		}
	}()
	step := func(start, stop []string) error {
		if e := ctx.Err(); e != nil {
			return e
		}
		// Do not interrupt a mount or jail creation between success and tracking.
		setup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Minute)
		defer cancel()
		if e := p.cmd(setup, os.Stderr, os.Stderr, start[0], start[1:]...); e != nil {
			uncertain = setup.Err() != nil
			return fmt.Errorf("%w: %v: %w", engine.ErrBuilder, start, e)
		}
		if len(stop) > 0 {
			undo = append(undo, stop)
		}
		return nil
	}
	tmpfs := func(path string) error {
		return step(append([]string{"/sbin/mount"}, l.Settings.TmpfsArgs(path)...), []string{"/sbin/umount", path})
	}
	if l.Task != nil {
		l.Packages = filepath.Join(work, "packages")
		if err = os.Mkdir(l.Packages, 0755); err != nil {
			return err
		}
		if l.Settings.TmpfsFor("data") {
			if err = tmpfs(l.Packages); err != nil {
				return
			}
		}
		if !l.resident {
			if err = p.inputPackages(shared, l.Packages, *l.Task); err != nil {
				return err
			}
		}
	}
	if memoryRoot || l.referenceArchive != "" {
		if err = os.Mkdir(root, 0755); err != nil {
			return
		}
		if memoryRoot {
			if err = tmpfs(root); err != nil {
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
		if err = step([]string{"/sbin/zfs", "snapshot", snap}, []string{"/sbin/zfs", "destroy", snap}); err != nil {
			return
		}
		if err = step([]string{"/sbin/zfs", "clone", "-o", "mountpoint=" + root, "-o", "readonly=off", snap, clone}, []string{"/sbin/zfs", "destroy", clone}); err != nil {
			return
		}
	} else {
		if err = p.copyTree(ctx, l.Base, root); err != nil {
			return errors.Join(engine.ErrBuilder, err)
		}
	}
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
	cache := l.Settings.CacheDir != "" && l.Task != nil && !l.Query && l.RemoteConfig == nil
	if cache {
		extra = append(extra, strings.TrimPrefix(cachePath(l.Settings), "/"))
	}
	for _, overlay := range l.Overlays {
		extra = append(extra, strings.TrimPrefix(overlay.target, "/"))
	}
	if l.Settings.ProcFS {
		extra = append(extra, "proc")
	}
	linux := l.Settings.Linux && (l.Arch == "amd64" || l.Arch == "i386")
	if linux {
		st, e := os.Lstat(filepath.Join(root, "compat"))
		linux = e == nil && st.IsDir()
		if linux {
			extra = append(extra, "compat/linux/proc")
		}
	}
	if err = prepareDirs(root, extra...); err != nil {
		return errors.Join(engine.ErrBuilder, err)
	}
	if cache && l.Settings.CacheStatic != "" {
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
	ip, distMode := "disable", "ro"
	if (l.Network || l.Settings.UnrestrictedNetwork && l.Task != nil) && !l.Settings.DenyNetwork {
		ip = "inherit"
		if l.RemoteConfig == nil && l.Task == nil {
			distMode = "rw"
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
	type mount struct{ src, dst, mode string }
	mode := "rw"
	if l.Query {
		mode = "ro"
	}
	mounts := []mount{
		{l.Ports, "/usr/ports", "ro"}, {l.Distfiles, "/distfiles", distMode}, {l.Packages, "/packages", mode},
	}
	if l.Source != "" {
		mounts = append(mounts, mount{l.Source, "/usr/src", "ro"})
	}
	if l.ExportRoot == "" && l.Manual == "" {
		if l.Settings.Immutable == "schg" && !cloneRoot {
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
			mounts = append(mounts, mount{src, path, "ro"})
		}
	}
	// Keep per-jail scratch independent of the scheduler and of the
	// read-only ports options mounted in each worker.
	if l.jailHooks != nil || l.Task != nil {
		if l.Settings.TmpfsFor("data") {
			if err = tmpfs(root + "/.p"); err != nil {
				return
			}
		}
		if err = prepareDirs(root, ".p/tmp", ".p/var/run"); err != nil {
			return
		}
	}
	if l.jailHooks != nil && l.Settings.TmpfsFor("data") {
		dest := root + "/var/db/ports"
		if err = tmpfs(dest); err != nil {
			return
		}
		if l.Options != "" {
			if err = CloneContents(ctx, l.Options, dest, ""); err != nil {
				return
			}
		}
	} else if l.Options != "" {
		mounts = append(mounts, mount{l.Options, "/var/db/ports", "ro"})
	}
	for _, overlay := range l.Overlays {
		mounts = append(mounts, mount{overlay.source, overlay.target, "ro"})
	}
	if cache {
		mounts = append(mounts, mount{l.Settings.CacheDir, cachePath(l.Settings), "rw"})
	}
	if l.Task != nil && !l.Query && l.RemoteConfig == nil {
		if matchesBase(l.Settings.TmpfsBlacklist, l.Task.Package) {
			scratch := filepath.Join(l.Settings.TmpfsScratch, filepath.Base(work))
			if err = os.Mkdir(scratch, 0755); err != nil {
				return
			}
			diskWork = scratch
			mounts = append(mounts, mount{diskWork, "/wrkdirs", "rw"})
		} else if size := l.Settings.MFSSize; size != "" {
			dst := root + "/wrkdirs"
			if err = step([]string{"/sbin/mdmfs", "-t", "-S", "-o", "async", "-s", size, "md", dst}, []string{"/sbin/umount", dst}); err != nil {
				return
			}
			mdWork = dst
		} else if !memoryRoot && l.Settings.TmpfsFor("wrkdir") {
			if err = tmpfs(root + "/wrkdirs"); err != nil {
				return
			}
		}
		if !memoryRoot && l.Settings.TmpfsFor("localbase") {
			if err = prepareDirs(root, "usr/local"); err != nil {
				return
			}
			if err = tmpfs(root + "/usr/local"); err != nil {
				return
			}
		}
	}
	for _, m := range mounts {
		dst := root + m.dst
		if err = step([]string{"/sbin/mount", "-t", "nullfs", "-o", m.mode, m.src, dst}, []string{"/sbin/umount", dst}); err != nil {
			return
		}
	}
	if err = step([]string{"/sbin/mount", "-t", "devfs", "devfs", root + "/dev"}, []string{"/sbin/umount", root + "/dev"}); err != nil {
		return
	}
	for _, args := range [][]string{{"ruleset", cmp.Or(l.Settings.DevFS, "4")}, {"rule", "applyset"}} {
		if err = step(append([]string{"/sbin/devfs", "-m", root + "/dev"}, args...), nil); err != nil {
			return
		}
	}
	for _, fs := range []struct {
		on             bool
		kind, src, dir string
	}{
		{l.Settings.FdescFS, "fdescfs", "fdesc", "/dev/fd"},
		{l.Settings.ProcFS, "procfs", "proc", "/proc"},
		{linux, "linprocfs", "linprocfs", "/compat/linux/proc"},
	} {
		if !fs.on {
			continue
		}
		dst := root + fs.dir
		if real, e := realDir(dst); e != nil || real != dst {
			return fmt.Errorf("unexpected %s mount target %s", fs.kind, dst)
		}
		if err = step([]string{"/sbin/mount", "-t", fs.kind, fs.src, dst}, []string{"/sbin/umount", dst}); err != nil {
			return
		}
	}
	if l.Manual != "" {
		l.mountLink = l.Settings.MasterMount(l.Manual)
	}
	owner, err = p.lease(work, name)
	if err != nil {
		return errors.Join(engine.ErrBuilder, err)
	}
	hookRoot := root
	if l.mountLink != "" {
		if err = makeMountLink(l.mountLink, root); err != nil {
			return errors.Join(engine.ErrBuilder, err)
		}
		defer func() {
			if !persistent {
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
	if err = step(params, []string{jail, "-r", name}); err != nil {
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
	if cache && l.Settings.CacheStatic != "" {
		if err = p.cmd(ctx, os.Stderr, os.Stderr, jexec, name, l.Settings.CachePrefix+"/bin/ccache-update-links"); err != nil {
			return
		}
	}
	if hook != nil {
		defer func() {
			if !persistent {
				err = errors.Join(err, hook("jail", 0, "stop"))
			}
		}()
		if err = hook("jail", 0, "start"); err != nil {
			return
		}
	}
	err = fn(name)
	persistent = err == nil && l.Manual != ""
	return err
}

func prepareDirs(root string, extra ...string) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	for _, dir := range append([]string{"dev", "etc", ".p", "var/db/ports", "usr/ports", "distfiles", "packages", "wrkdirs"}, extra...) {
		if err = r.MkdirAll(dir, 0755); err != nil {
			return err
		}
		path := filepath.Join(root, dir)
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil || path != resolved {
			return fmt.Errorf("unexpected mount target %s", path)
		}
	}
	return nil
}

func PortsDir(registry, tree string) (string, error) {
	if !build.Valid(tree) {
		return "", fmt.Errorf("invalid tree %q", tree)
	}
	ports, err := registered(filepath.Join(registry, "ports", tree, "mnt"))
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(ports, "ports/Mk/bsd.port.mk")); err == nil {
		return realDir(filepath.Join(ports, "ports"))
	}
	return ports, nil
}
