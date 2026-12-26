package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/config"
	"poudriere/internal/freebsd"
)

func jailInfo(c config.Settings, o config.Options, dir string, showTree bool) error {
	printField := func(label, value string) { fmt.Printf("%-19s%s\n", label+":", value) }
	printField("Jail name", o.Jail)
	printField("Jail version", field(dir, "version"))
	if vcs := field(dir, "version_vcs"); vcs != "" {
		printField("Jail vcs version", vcs)
	}
	for _, key := range []string{"arch", "method", "mount", "fs", "kernel"} {
		attr := key
		if key == "mount" {
			attr = "mnt"
		}
		value := field(dir, attr)
		if key != "kernel" || value != "" {
			printField("Jail "+key, value)
		}
	}
	stamp := func(n int64) string { return time.Unix(n, 0).Format("2006-01-02 15:04:05") }
	if ts, e := strconv.ParseInt(field(dir, "timestamp"), 10, 64); e == nil {
		printField("Jail updated", stamp(ts))
	}
	enabled := "disabled"
	if field(dir, "pkgbase") == "1" {
		enabled = "enabled"
	}
	printField("Jail pkgbase", enabled)
	if !showTree {
		return nil
	}
	tree := filepath.Join(c.Registry, "ports", o.Tree)
	if st, e := os.Stat(tree); e != nil || !st.IsDir() {
		return nil
	}
	printField("Tree name", o.Tree)
	printField("Tree method", cmp.Or(field(tree, "method"), "-"))
	var b build.Summary
	if store, e := build.Open(filepath.Join(c.Data, "logs/bulk")); e == nil {
		defer store.Close()
		b, _ = store.Summary(o.Master(), "latest")
		b = store.StatusTimes(b)
	}
	printField("Status", b.Status)
	if ts, e := strconv.ParseInt(b.Started, 10, 64); e == nil && ts > 0 {
		printField("Building started", stamp(ts))
		elapsed := elapsedTime(b)
		if days := b.Seconds() / 86400; days == 1 {
			elapsed = "1 day, " + elapsed
		} else if days > 1 {
			elapsed = fmt.Sprintf("%d days, %s", days, elapsed)
		}
		printField("Elapsed time", elapsed)
		for _, name := range []string{"built", "failed", "ignored", "skipped", "total", "left"} {
			n := b.Count(name)
			if name == "total" {
				n = b.Count("queued")
			}
			if name == "left" {
				n = b.Count("queued") - b.Count("built") - b.Count("failed") - b.Count("ignored") - b.Count("skipped")
			}
			printField("Packages "+name, strconv.Itoa(n))
		}
	}
	return nil
}

func validBranch(v string) bool {
	for _, part := range strings.Split(v, "/") {
		if !validName(part) {
			return false
		}
	}
	return true
}

func checkSourceFlags(f flags, method string) error {
	vcs := strings.HasPrefix(method, "git") || strings.HasPrefix(method, "svn")
	src := method == "src" || strings.HasPrefix(method, "src=")
	if f.has('b') && !src && !vcs {
		return errors.New("-b is only used with -m src")
	}
	if f.has('B') {
		if !vcs && !src {
			return errors.New("-B only works with -m git|svn, or -m src= with -b")
		}
		if src && !f.has('b') {
			return errors.New("-m src with -B requires -b")
		}
		if !f.has('K') {
			return errors.New("pkgbase build needs a kernel specified with -K")
		}
	}
	if f.has('K') && !validKernel(f.get('K')) {
		return errors.New("invalid kernel name")
	}
	if f.has('P') && !vcs && !src {
		return errors.New("-P requires a source build")
	}
	return nil
}

func sourceWorld(ctx context.Context, c config.Settings, f flags, src, mnt, arch string) error {
	if !filepath.IsAbs(src) {
		return errors.New("source path must be absolute")
	}
	if f.has('P') {
		patch, err := filepath.Abs(f.get('P'))
		if err != nil {
			return err
		}
		if err = runTool(ctx, "/usr/bin/patch", "-d", src, "-p0", "-i", patch); err != nil {
			return err
		}
	}
	target, cpu := freebsd.Arch(arch)
	if f.has('K') {
		if !validKernel(f.get('K')) {
			return errors.New("invalid kernel name")
		}
		for _, kernel := range strings.Fields(f.get('K')) {
			if _, err := os.Stat(filepath.Join(src, "sys", target, "conf", kernel)); err != nil {
				return fmt.Errorf("Unable to find specified KERNCONF: %s", kernel)
			}
		}
	}
	args := []string{"-C", src, "TARGET=" + target, "TARGET_ARCH=" + cpu}
	args = append(args, c.WorldArgs...)
	if n := f.get('J'); n != "" {
		count, err := strconv.Atoi(n)
		if err != nil || count < 1 {
			return errors.New("invalid -J")
		}
		args = append(args, "-j", n)
	} else if c.Workers > 0 {
		args = append(args, "-j", strconv.Itoa(c.Workers))
	}
	// Keep host make settings out of jail builds. FreeBSD reads SRC_ENV_CONF
	// very early, so pass these through the environment to recursive makes.
	conf, err := os.MkdirTemp("", "poudriere-world-*")
	if err != nil {
		return err
	}
	defer os.RemoveAll(conf)
	env, err := worldConfig(c.Registry, conf, f.get('z'), f.get('j'))
	if err != nil {
		return err
	}
	if c.WorldObjDir != "" {
		env = append(env, "MAKEOBJDIRPREFIX="+c.WorldObjDir)
	}
	if c.CacheDir != "" {
		if st, err := os.Stat("/usr/local/libexec/ccache/world"); err == nil && st.IsDir() {
			env = append(env, "CCACHE_DIR="+c.CacheDir, "WITH_CCACHE_BUILD=yes")
		}
	}
	if err := stageSource(ctx, src, mnt, conf); err != nil {
		return err
	}
	if f.has('K') {
		args = append(args, "KERNCONF="+f.get('K'))
	}
	makeTarget := func(target string, opts ...string) error {
		flags := append(slices.Clone(args), opts...)
		cmd := exec.CommandContext(ctx, "/usr/bin/make", append(flags, target)...)
		cmd.Env = append(os.Environ(), env...)
		cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
		if err := cmd.Run(); err != nil {
			return fmt.Errorf("make %s: %w", target, err)
		}
		return nil
	}
	if f.has('b') {
		if err := makeTarget("buildworld"); err != nil {
			return err
		}
		if f.has('K') {
			if err := makeTarget("buildkernel"); err != nil {
				return err
			}
		}
	}
	dest := "DESTDIR=" + mnt
	for _, target := range []string{"installworld", "distrib-dirs"} {
		if err := makeTarget(target, dest, "DB_FROM_SRC=1"); err != nil {
			return err
		}
	}
	if err := makeTarget("distribution", dest); err != nil {
		return err
	}
	if f.has('K') {
		if err := makeTarget("installkernel", dest, "NO_INSTALLEXTRAKERNELS=no"); err != nil {
			return err
		}
	}
	if !f.has('X') && freebsd.Emulated(arch) {
		if err := makeTarget("native-xtools"); err != nil {
			return err
		}
		if err := makeTarget("native-xtools-install", dest); err != nil {
			return err
		}
	}
	if f.has('u') {
		for _, target := range []string{"delete-old", "delete-old-libs"} {
			if err := makeTarget(target, dest, "BATCH_DELETE_OLD_FILES=yes"); err != nil {
				return err
			}
		}
	}
	if f.has('B') {
		repo := filepath.Join(c.Data, "images", f.get('j')+"-repo")
		opts := []string{dest, "REPODIR=" + repo, "NO_INSTALLEXTRAKERNELS=no"}
		if c.SigningKey != "" {
			opts = append(opts, "PKG_REPO_SIGNING_KEY="+c.SigningKey)
		}
		if f.has('u') {
			err = makeTarget("update-packages", append(opts, "IGNORE_OSMAJOR=y")...)
			var status *exec.ExitError
			if errors.As(err, &status) && status.ExitCode() == 2 {
				err = makeTarget("packages", opts...)
			}
		} else {
			err = makeTarget("packages", opts...)
		}
		if err != nil {
			return err
		}
		b := buildOptions{Options: config.Options{Jail: f.get('j')}}
		return b.hooks(ctx, c, repo)("jail", 0, "pkgbase", repo)
	}
	return nil
}

var pkgVersion = regexp.MustCompile(`^([0-9]{1,2})(?:\.([0-9]{1,2}))?(?:-[A-Za-z0-9._-]+)?$`)

func pkgbaseArgs(mnt, version, arch string) ([]string, error) {
	parts := pkgVersion.FindStringSubmatch(version)
	if parts == nil {
		return nil, fmt.Errorf("invalid pkgbase version %q", version)
	}
	_, cpu := freebsd.Arch(arch)
	args := []string{"-o", "IGNORE_OSVERSION=yes", "-o", "REPOS_DIR=" + mnt + "/etc/pkg", "-o", "ABI=FreeBSD:" + parts[1] + ":" + cpu}
	if parts[2] != "" {
		minor, _ := strconv.Atoi(parts[2])
		args = append(args, "-o", fmt.Sprintf("OSVERSION=%s%02d000", parts[1], minor))
	}
	return append(args, "-r", mnt), nil
}

func pkgbase(ctx context.Context, f flags, mnt, version, arch, method string, update bool) error {
	args, err := pkgbaseArgs(mnt, version, arch)
	if err != nil {
		return err
	}
	run := func(op ...string) error { return runTool(ctx, "/usr/sbin/pkg", append(slices.Clone(args), op...)...) }
	if !update {
		base := f.get('U')
		_, repo, explicit := strings.Cut(method, "=")
		if explicit {
			if base == "" || !validBranch(strings.TrimPrefix(repo, "/")) {
				return errors.New("specify -U and a repository for -m pkgbase=repodir")
			}
		} else {
			if base != "" {
				return errors.New("cannot specify -U with -m pkgbase")
			}
			base = "pkg+https://pkg.FreeBSD.org"
			minor := pkgVersion.FindStringSubmatch(version)[2]
			if minor == "" {
				minor = "${VERSION_MINOR}"
			}
			repo = "base_release_" + minor
		}
		_, cpu := freebsd.Arch(arch)
		major := pkgVersion.FindStringSubmatch(version)[1]
		location := strings.TrimRight(base, "/") + "/FreeBSD:" + major + ":" + cpu + "/" + strings.TrimLeft(repo, "/")
		site := map[string]any{"url": location, "enabled": true, "mirror_type": "none"}
		if strings.HasPrefix(base, "pkg+") {
			site["mirror_type"] = "srv"
		}
		if !explicit {
			site["signature_type"] = "fingerprints"
			keys := "/usr/share/keys/pkgbase-" + major
			if _, e := os.Stat(keys); os.IsNotExist(e) {
				keys = "/usr/share/keys/pkg"
			}
			site["fingerprints"] = keys
		}
		raw, e := json.Marshal(map[string]any{"pkgbase": site})
		if e != nil {
			return e
		}
		if e = os.MkdirAll(mnt+"/etc/pkg", 0755); e != nil {
			return e
		}
		if e = os.WriteFile(mnt+"/etc/pkg/pkgbase.conf", raw, 0644); e != nil {
			return e
		}
	}
	if err = run("update", "-f", "-r", "pkgbase"); err != nil {
		return err
	}
	if update {
		return run("upgrade", "-y", "-r", "pkgbase")
	}
	cmd := exec.CommandContext(ctx, "/usr/sbin/pkg", append(args, "search", "-qCx", "-r", "pkgbase", "^FreeBSD-.*")...)
	cmd.Stderr = os.Stderr
	out, err := cmd.Output()
	if err != nil {
		return err
	}
	skip := regexp.MustCompile(`-(man|dbg|tests|kernel|src)(-|$)`)
	var packages []string
	for _, line := range strings.Fields(string(out)) {
		if !strings.HasPrefix(line, "FreeBSD-") || strings.HasPrefix(line, "FreeBSD-set-") {
			continue
		}
		if !skip.MatchString(line) || strings.HasPrefix(line, "FreeBSD-src-sys-") {
			packages = append(packages, line)
		}
	}
	if len(packages) == 0 {
		return errors.New("no base packages available")
	}
	if f.has('K') {
		packages = append(packages, "FreeBSD-kernel-"+strings.ToLower(f.get('K')))
	}
	return run(append([]string{"install", "-yU", "-r", "pkgbase"}, packages...)...)
}

// Never follow entries or remove a similarly prefixed jail's content.
func cleanJail(ctx context.Context, c config.Settings, jail string, what []string) error {
	return cleanJailData(ctx, c, jail, what, true)
}

func cleanJailData(ctx context.Context, c config.Settings, jail string, what []string, removeMounts bool) error {
	paths := map[string]int{"cache": 1, "images": 1, "packages": 1, "wrkdirs": 1, "logs": 2, "logs/bulk/latest-per-pkg": 3}
	all := slices.Contains(what, "all")
	for _, item := range what {
		if item != "all" && (!validName(item) || paths[item] == 0) {
			return fmt.Errorf("invalid cleanup category %q", item)
		}
	}
	if all {
		paths["state"] = 1
	}
	if removeMounts {
		// Only stale directories are eligible. removeManaged rejects live mounts.
		paths[".m"] = 1
	}
	other, err := os.ReadDir(filepath.Join(c.Registry, "jails"))
	if err != nil {
		return err
	}
	for dir, depth := range paths {
		if dir != ".m" && !all && !slices.Contains(what, strings.Split(dir, "/")[0]) {
			continue
		}
		path := filepath.Join(c.Data, dir)
		real, e := filepath.EvalSymlinks(path)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil || real != path || real == "/" {
			return fmt.Errorf("unsafe data directory %s", path)
		}
		var targets []string
		e = filepath.WalkDir(path, func(p string, d fs.DirEntry, e error) error {
			if e != nil {
				return e
			}
			if p == path {
				return nil
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			level := strings.Count(strings.TrimPrefix(p, path+"/"), "/") + 1
			if level == depth && !(dir == "logs" && d.Name() == "latest-per-pkg") && strings.HasPrefix(d.Name(), jail+"-") {
				for _, reg := range other {
					if reg.Name() != jail && strings.HasPrefix(reg.Name(), jail+"-") && strings.HasPrefix(d.Name(), reg.Name()+"-") {
						if d.IsDir() {
							return fs.SkipDir
						}
						return nil
					}
				}
				targets = append(targets, p)
				if d.IsDir() {
					return fs.SkipDir
				}
			}
			if d.IsDir() && level >= depth {
				return fs.SkipDir
			}
			return nil
		})
		if e != nil {
			return e
		}
		for _, p := range targets {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if st, e := os.Lstat(p); e == nil && st.IsDir() {
				e = removeManaged(ctx, p, "")
				if e != nil {
					return e
				}
			} else if e = os.Remove(p); e != nil {
				return e
			}
		}
	}
	if all || slices.Contains(what, "logs") {
		root := filepath.Join(c.Data, "logs/bulk")
		if _, e := os.Stat(root); e == nil {
			return build.Publish("top", root)
		}
	}
	return nil
}
