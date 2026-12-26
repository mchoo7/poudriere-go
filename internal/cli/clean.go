package cli

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/config"
	"poudriere/internal/engine"
	"poudriere/internal/freebsd"
)

func clean(ctx context.Context, o config.Options, kind string, args []string) (int, error) {
	spec := map[string]string{"logclean": "aB:j:p:nN:vw:yz:", "pkgclean": "AaCj:J:f:nNO:p:rRuvyz:", "distclean": "af:J:np:vy"}
	f, rest, e := parseFlags(args, spec[kind])
	if e != nil {
		return usageError(kind, e)
	}
	if kind == "pkgclean" {
		if !f.has('j') {
			c, err := o.Load()
			if err != nil {
				return 1, err
			}
			return terminal(c.Colors).requireJail(kind, false)
		}
		o, e = selectors(o, f)
		if e != nil {
			return usageError(kind, e)
		}
	} else {
		o.Jail = f.get('j')
		o.Tree = f.get('p')
		o.Set = f.get('z')
	}
	c, e := o.Load()
	if e != nil {
		return 1, e
	}
	if kind == "pkgclean" {
		if absent(c.Registry, "jails", o.Jail) {
			return terminal(c.Colors).missingJail(kind, o.Jail)
		}
		if f.has('p') && absent(c.Registry, "ports", o.Tree) {
			return terminal(c.Colors).missingTree(kind, o.Tree, false)
		}
		if f.has('r') && !f.has('C') {
			return terminal(c.Colors).diagnostic(64, kind, "-r requires -C", false)
		}
		if f.has('C') && f.has('f') {
			return terminal(c.Colors).diagnostic(64, kind, "-C and -f cannot be combined", false)
		}
		if !f.has('a') && !f.has('A') && !f.has('f') && len(rest) == 0 {
			return terminal(c.Colors).diagnostic(64, kind, "no packages specified", false)
		}
	}
	if kind == "distclean" {
		for _, tree := range f['p'] {
			if !validName(tree) || absent(c.Registry, "ports", tree) {
				return terminal(c.Colors).diagnostic(1, kind, "no such ports tree: "+tree, false)
			}
		}
		if c.Distfiles == "no" {
			return terminal(c.Colors).diagnostic(64, kind, "distfile caching is disabled (DISTFILES_CACHE=no)", false)
		}
		if st, err := os.Stat(c.Distfiles); err != nil || !st.IsDir() {
			return terminal(c.Colors).diagnostic(1, kind, "invalid DISTFILES_CACHE directory: "+c.Distfiles, false)
		}
		if f.has('a') {
			if len(rest) > 0 {
				return terminal(c.Colors).diagnostic(64, kind, "cannot combine -a with port arguments", false)
			}
			delete(f, 'f')
		} else if f.has('f') && len(rest) > 0 {
			return terminal(c.Colors).diagnostic(64, kind, "cannot combine -f with port arguments", false)
		} else if !f.has('f') && len(rest) == 0 {
			return terminal(c.Colors).diagnostic(64, kind, "no packages specified", false)
		}
	}
	if kind == "logclean" {
		count := len(rest)
		if f.has('a') {
			count++
		}
		if f.has('N') {
			count++
		}
		if count != 1 {
			return usageError(kind, nil)
		}
		err := cleanLogs(ctx, c, f, rest)
		if errors.Is(err, errLogcleanBusy) {
			return 124, err
		}
		return result(err)
	}
	b := buildOptions{Options: o}
	if f.has('f') && len(rest) > 0 || f.has('A') && f.has('a') {
		return usageError(kind, nil)
	}
	for _, path := range f['f'] {
		if e = b.list(path); e != nil {
			return terminal(c.Colors).diagnostic(64, kind, "no such list of packages: "+path, false)
		}
	}
	b.Origins = append(b.Origins, rest...)
	if (f.has('a') || f.has('A')) == (len(b.Origins) > 0) {
		return usageError(kind, nil)
	}
	for _, origin := range b.Origins {
		if !freebsd.ValidOrigin(origin) {
			return 64, fmt.Errorf("invalid origin %q", origin)
		}
	}
	if kind == "distclean" {
		return result(cleanDist(ctx, c, f, b.Origins))
	}
	if kind == "pkgclean" {
		b.mount = masterMount(c, b.Master(), false)
		source, st, err := freebsd.CleanupSource(c.PackageDir(o.Master()), c.FlatRepo)
		if err != nil {
			return 1, err
		}
		if st != nil {
			message(time.Now(), "Cleaning in previously failed build directory")
		}
		present, err := hasPackages(source)
		if err != nil {
			return 1, err
		}
		if !present {
			message(time.Now(), "No packages exist for %s", o.Master())
			return 0, nil
		}
	}
	if needsDaemon() {
		return forward(ctx, c, kind, args, f.has('n'))
	}
	return result(cleanPackages(ctx, c, f, b))
}

func approved(f flags, paths []string) bool {
	slices.Sort(paths)
	for _, path := range paths {
		fmt.Println(path)
	}
	return len(paths) > 0 && !f.has('n') && (f.has('y') || confirm(fmt.Sprintf("Remove %d entries?", len(paths))))
}

func purgeLogs(s *build.Store, root, master string, names []string) error {
	dir := filepath.Join(root, master)
	if info, e := os.Lstat(dir); e != nil || !info.IsDir() {
		return errors.New("invalid log directory")
	}
	r, e := os.OpenRoot(dir)
	if e != nil {
		return e
	}
	defer r.Close()
	for _, name := range names {
		b, e := s.Summary(master, name)
		if e != nil {
			return e
		}
		if b.Active() || b.Status == "" {
			return fmt.Errorf("build %s in use", name)
		}
		if e = s.RemoveBuild(master, name, r.RemoveAll); e != nil {
			return e
		}
	}
	history, e := s.History(master)
	if e != nil {
		return e
	}
	for _, alias := range []string{"latest", "latest-done"} {
		target, e := r.Readlink(alias)
		if e != nil || !slices.Contains(names, filepath.Base(target)) {
			continue
		}
		if e = r.Remove(alias); e != nil {
			return e
		}
		for _, b := range history {
			if alias == "latest-done" && (!b.Completed() || !build.CommitEnabled(r, b.Name)) {
				continue
			}
			if e = r.Symlink(b.Name, alias); e != nil {
				return e
			}
			break
		}
	}
	return nil
}

func cleanDist(ctx context.Context, c config.Settings, f flags, origins []string) error {
	start := time.Now()
	jobs := cmp.Or(c.PrepareJobs, cmp.Or(c.Workers, runtime.NumCPU())*5/4)
	if f.has('J') {
		n, e := strconv.Atoi(f.get('J'))
		if e != nil || n < 1 || n > 1248 {
			return errors.New("invalid -J")
		}
		jobs = n
	}
	trees := f['p']
	if len(trees) == 0 {
		trees = []string{"default"}
	}
	cache := c.Distfiles
	keep := map[string]bool{}
	for _, tree := range trees {
		if !validName(tree) {
			return errors.New("invalid tree")
		}
		pin, e := freebsd.PinRegistration(filepath.Join(c.Registry, "ports", tree))
		if e != nil {
			return e
		}
		defer pin.Close()
		src, e := freebsd.PortsDir(c.Registry, tree)
		if e != nil {
			return e
		}
		if cache == "" {
			cache = filepath.Join(src, "distfiles")
		}
		if !filepath.IsAbs(cache) || filepath.Clean(cache) != cache || cache == "/" || cache == src || strings.HasPrefix(src, cache+"/") {
			return errors.New("unsafe distfile cache")
		}
		if _, err := os.Stat(src + "/Mk/bsd.port.mk"); runtime.GOOS == "freebsd" && !os.IsNotExist(err) {
			if err != nil {
				return err
			}
			cmd := exec.CommandContext(ctx, "/usr/bin/make", "-C", src+"/ports-mgmt/pkg", "-V", "${PORTS_FEATURES}")
			cmd.Env = []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin", "PORTSDIR=" + src, "__MAKE_CONF=/dev/null"}
			if data, e := cmd.Output(); e == nil {
				feats := strings.Fields(string(data))
				if b, _ := os.ReadFile(src + "/Mk/bsd.options.mk"); bytes.Contains(b, []byte("SELECTED_OPTIONS")) {
					feats = append(feats, "SELECTED_OPTIONS")
				}
				if len(feats) > 0 {
					message(start, "Ports supports: %s", strings.Join(feats, " "))
				}
			}
			if _, e := os.Stat(src + "/MOVED"); e == nil {
				message(start, "Loading MOVED for %s", src)
			}
			message(start, "Gathering all expected distfiles for ports tree '%s'", tree)
			files, e := freebsd.DistinfoFiles(ctx, src, origins, jobs, !c.NoPackageBuilding)
			if e != nil {
				return e
			}
			for _, path := range files {
				if e = freebsd.ReadDistinfo(path, keep); e != nil {
					return e
				}
			}
			continue
		}
		// Copied snapshots without a working ports framework.
		roots := []string{src}
		if len(origins) > 0 {
			roots = nil
			for _, spec := range origins {
				origin, _, _ := strings.Cut(spec, "~")
				origin, _, _ = strings.Cut(origin, "@")
				path := filepath.Join(src, origin)
				if st, err := os.Lstat(path); err != nil || !st.IsDir() {
					return fmt.Errorf("unknown port %q", origin)
				}
				roots = append(roots, path)
			}
		}
		for _, dir := range roots {
			if e = filepath.WalkDir(dir, func(path string, d fs.DirEntry, e error) error {
				if e != nil {
					return e
				}
				if ctx.Err() != nil {
					return ctx.Err()
				}
				if d.IsDir() && (path == cache || strings.HasPrefix(d.Name(), ".")) {
					return filepath.SkipDir
				}
				if !d.Type().IsRegular() || !strings.HasPrefix(d.Name(), "distinfo") {
					return nil
				}
				return freebsd.ReadDistinfo(path, keep)
			}); e != nil {
				return e
			}
		}
	}
	message(start, "Gathering list of actual distfiles")
	if len(keep) == 0 {
		return errors.New("Something went wrong. All distfiles would have been removed.")
	}
	if real, e := filepath.EvalSymlinks(cache); e != nil || real != cache {
		return errors.New("invalid distfile cache")
	}
	root, e := os.OpenRoot(cache)
	if e != nil {
		return e
	}
	defer root.Close()
	var paths, dirs []string
	seen := map[uint64]bool{}
	var size int64
	fi, e := root.Stat(".")
	if e != nil {
		return e
	}
	dev := fi.Sys().(*syscall.Stat_t).Dev
	e = fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if path != "." && strings.HasPrefix(d.Name(), ".") {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		if d.IsDir() && path != "." {
			st, e := d.Info()
			if e != nil {
				return e
			}
			if st.Sys().(*syscall.Stat_t).Dev != dev {
				return filepath.SkipDir
			}
			dirs = append(dirs, path)
		}
		if d.Type().IsRegular() && !keep[path] {
			st, e := d.Info()
			if e != nil {
				return e
			}
			stat := st.Sys().(*syscall.Stat_t)
			if !seen[uint64(stat.Ino)] {
				seen[uint64(stat.Ino)] = true
				size += int64(stat.Blocks) * 512
			}
			paths = append(paths, path)
		}
		return ctx.Err()
	})
	if e != nil {
		return e
	}
	if len(paths) == 0 {
		message(start, "No stale distfiles to cleanup.")
		return nil
	}
	message(start, "Calculating size for found files... done")
	message(start, "These stale distfiles will be deleted:")
	slices.Sort(paths)
	for _, path := range paths {
		fmt.Println(filepath.Join(cache, path))
	}
	human := humanSize(size)
	message(start, "Removing these %d stale distfiles will free: %s", len(paths), human)
	if f.has('n') {
		message(start, "Dry run: not cleaning anything.")
		return nil
	}
	if !f.has('y') && !confirm("Proceed?") {
		return nil
	}
	for _, p := range paths {
		if e = ctx.Err(); e != nil {
			return e
		}
		st, e := root.Lstat(p)
		if e != nil {
			return e
		}
		if !st.Mode().IsRegular() {
			return fmt.Errorf("distfile changed type: %s", p)
		}
		if e = root.Remove(p); e != nil {
			return e
		}
	}
	for _, dir := range slices.Backward(dirs) {
		if st, e := root.Lstat(dir); e == nil && st.IsDir() {
			if err := root.Remove(dir); err != nil && !errors.Is(err, syscall.ENOTEMPTY) && !os.IsNotExist(err) {
				return err
			}
		}
	}
	message(start, "Removing files... done")
	return nil
}

func cleanPackages(ctx context.Context, c config.Settings, f flags, b buildOptions) error {
	if f.has('A') && f.has('C') {
		return errors.New("invalid pkgclean selection")
	}
	p, err := freebsd.RegisteredPool(b.Options, c, 1)
	if err != nil {
		return err
	}
	defer p.Close()
	guard, err := sharedStartup(c.SharedLockDir, b.Master())
	if err != nil {
		return err
	}
	defer guard.Close()
	if err = p.Recover(ctx); err != nil {
		return err
	}
	if active, err := freebsd.MasterRunning(ctx, b.Master()); err != nil {
		return err
	} else if active {
		return fmt.Errorf("jail already running: %s", b.Master())
	}
	if err = p.Trees(c.Registry, strings.Fields(strings.Join(f['O'], " "))); err != nil {
		return err
	}
	return b.withMaster(ctx, p, c, func() error { return prunePackages(ctx, c, f, b, p) })
}

func prunePackages(ctx context.Context, c config.Settings, f flags, b buildOptions, p *freebsd.Pool) (err error) {
	p.Hook = b.hooks(ctx, c, c.PackageDir(b.Master()))
	selected := map[string]bool{}
	if !f.has('A') {
		b.All = f.has('a')
		b.PrepareJobs = max(c.PrepareJobs, 1)
		if f.has('J') {
			workers, prepare, split := strings.Cut(f.get('J'), ":")
			if !split {
				prepare = workers
			}
			n, err := strconv.Atoi(workers)
			jobs, e := strconv.Atoi(prepare)
			if err != nil || e != nil || n < 1 || n > 999 || jobs < 1 || jobs > 999 {
				return errors.New("invalid -J")
			}
			b.PrepareJobs = jobs
		}
		graph, e := p.Plan(ctx, b.Selection)
		if e != nil {
			return e
		}
		for _, t := range graph.Tasks() {
			if !f.has('C') {
				for _, pkg := range t.Archives() {
					selected[pkg] = true
				}
				continue
			}
			for _, spec := range b.Origins {
				spec, _, _ = strings.Cut(spec, "~")
				origin, _, _ := strings.Cut(t.Origin, "@")
				if t.Origin == spec || origin == spec || origin+"@all" == spec {
					for _, pkg := range t.Archives() {
						selected[pkg] = true
					}
				}
			}
		}
	}
	tx, e := p.Repository(ctx, fmt.Sprintf("clean-%d", time.Now().UnixNano()), true)
	if e != nil {
		return e
	}
	defer func() { err = errors.Join(err, tx.Close()) }()
	tx.PruneRestricted = f.has('R') || c.Restricted
	deleted, buildRepo, force := "0", "1", "0"
	if f.has('N') {
		buildRepo = "0"
	}
	if f.has('u') {
		force = "1"
	}
	removed, e := tx.Prune(selected, f.has('C'), f.has('r'), func(list []string) bool {
		if len(list) > 0 {
			deleted = "1"
		}
		return approved(f, list) || f.has('u') && len(list) == 0 && !f.has('n')
	})
	if e != nil || !removed {
		return e
	}
	p.UseRepository(tx)
	hook := b.hooks(ctx, c, tx.Path())
	if len(f['N']) == 0 && tx.Count() != 0 {
		if e = p.BuildRepo(ctx, hook); e != nil {
			return e
		}
	}
	if tx.CleaningBuild() {
		if e = tx.CommitCleanup(); e != nil {
			return e
		}
		hook = b.hooks(ctx, c, tx.Path())
	} else if len(f['N']) < 2 {
		g, _ := engine.Plan(nil)
		if e = tx.Publish(ctx, g, nil); e != nil {
			return e
		}
		hook = b.hooks(ctx, c, tx.PublishedPath())
		if buildRepo == "1" && tx.Count() != 0 {
			if e = hook("pkgrepo", 0, "publish", tx.PublishedPath()); e != nil {
				return e
			}
		}
	}
	return hook("pkgclean", 0, "done", deleted, buildRepo, force)
}
