package freebsd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"syscall"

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
