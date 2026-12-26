package cli

import (
	"bufio"
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"poudriere/internal/config"
	"poudriere/internal/freebsd"
)

var nameRE = regexp.MustCompile("^[a-zA-Z0-9_][a-zA-Z0-9_+.-]*$")

// Set names may contain a flavor selector. Do not relax the rules
// for jail, ports tree, or dataset names.
func validSet(name string) bool { return validName(strings.ReplaceAll(name, "@", "_")) }

func validName(name string) bool { return nameRE.MatchString(name) }
func field(dir, key string) string {
	b, _ := os.ReadFile(filepath.Join(dir, key))
	return strings.TrimSpace(string(b))
}
func runTool(ctx context.Context, tool string, args ...string) error {
	cmd := exec.CommandContext(ctx, tool, args...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("%s: %w", tool, err)
	}
	return nil
}

// Match confirm_if_tty for jail and ports deletion only. A character
// device such as /dev/null is not necessarily a terminal.
func confirmDelete(prompt string) bool {
	var size [4]uint16
	_, _, errno := syscall.Syscall(syscall.SYS_IOCTL, os.Stdin.Fd(), syscall.TIOCGWINSZ, uintptr(unsafe.Pointer(&size)))
	return errno != 0 || confirm(prompt)
}

func confirm(prompt string) bool {
	fmt.Fprint(os.Stderr, prompt, " [y/N] ")
	answer, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	}
	return false
}
func lockDir(path string) (*os.File, error) {
	dir, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(dir.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		dir.Close()
		return nil, fmt.Errorf("%s in use: %w", path, err)
	}
	return dir, nil
}
func manage(ctx context.Context, o config.Options, kind string, args []string, unprivileged bool) (int, error) {
	jail := kind == "jail"
	spec := "B:cDFuU:dklp:qf:nM:m:vy"
	actions := "cdlu"
	if jail {
		spec = "bBiJ:j:v:a:z:m:nf:M:sdkK:lqcip:r:uU:t:z:P:S:DxXC:y"
		actions = "cdilskur"
	}
	f, rest, err := parseFlags(args, spec)
	if err != nil || len(rest) > 0 {
		return usageError(kind, err)
	}
	var action byte
	for i := range actions {
		if f.has(actions[i]) {
			if action != 0 {
				return usageError(kind, nil)
			}
			action = actions[i]
		}
	}
	if action == 0 {
		return usageError(kind, nil)
	}
	op := kind + " " + map[byte]string{
		'c': "create", 'd': "delete", 'l': "list", 'u': "update",
		'i': "info", 's': "start", 'k': "stop", 'r': "rename",
	}[action]
	name := cmp.Or(f.get('p'), "default")
	reg := "ports"
	if jail {
		reg = "jails"
		name = f.get('j')
		o.Jail = name
	}
	if action != 'l' && jail && name == "" {
		return usageError(op, errors.New("specify a jail with -j"))
	}
	if action == 'c' && strings.Contains(name, ".") || action == 'r' && strings.Contains(f.get('r'), ".") {
		return 1, fmt.Errorf("%s names cannot contain a period", kind)
	}
	if action != 'l' && !validName(name) {
		return usageError(op, errors.New("missing or invalid name"))
	}
	if jail {
		o.Tree = f.get('p')
		o.Set = f.get('z')
		if o.Tree != "" && !validName(o.Tree) || o.Set != "" && !validSet(o.Set) {
			return 64, errors.New("invalid jail selector")
		}
	} else {
		o.Tree = name
		o.ImplicitTree = !f.has('p')
	}
	c, err := o.Load()
	if err != nil {
		return 1, err
	}
	base := filepath.Join(c.Registry, reg)
	if action == 'l' {
		return result(listCatalog(base, jail, f.has('n'), f.has('q')))
	}
	if jail && (action == 's' || action == 'k' || action == 'i') {
		o.Tree = cmp.Or(o.Tree, "default")
		masterMount(c, o.Master(), false)
	}
	if action == 's' && jail && absent(c.Registry, "ports", o.Tree) {
		return terminal(c.Colors).missingTree(op, o.Tree, false)
	}
	remote := action != 'i' && unprivileged
	if remote && action == 'd' && !f.has('y') {
		if !confirmDelete("Delete " + kind + " " + name + "?") {
			return 1, fmt.Errorf("deletion of %s %s cancelled", kind, name)
		}
		args = append([]string{"-y"}, args...)
	}
	if remote && jail && action != 'c' && action != 'u' {
		if action == 'd' && absent(c.Registry, reg, name) {
			terminal(c.Colors).notice("[00:00:00]", c.Colors.Warn, "Warning", "Jail does not exist. Proceeding with cleanup.", false)
		}
		return forward(ctx, c, kind, args, false)
	}
	// An invalid import can only report an error. Check for a duplicate
	// name as usual, without creating a registry just to lock it.
	missingRoot := jail && action == 'c' && f.get('m') == "null" && f.get('M') == ""
	if !remote && action != 'i' && !missingRoot {
		if err = os.MkdirAll(base, 0755); err != nil {
			return 1, err
		}
		lock, err := lockDir(base)
		if err != nil {
			return 1, err
		}
		defer lock.Close()
	}
	if jail && (action == 's' || action == 'k') {
		master := o.Master()
		if action == 's' && runtime.GOOS == "freebsd" {
			startup, e := sharedStartup(c.SharedLockDir, master)
			if errors.Is(e, syscall.EWOULDBLOCK) {
				return terminal(c.Colors).diagnostic(1, op, "jail already running: "+master, false)
			}
			if e != nil {
				return 1, e
			}
			defer startup.Close()
		}
		if action == 'k' {
			if stopped, e := stopBuild(ctx, c.Data, master); stopped || e != nil {
				return result(e)
			}
		}
		guard, e := lockMaster(c.Data, master)
		if errors.Is(e, syscall.EWOULDBLOCK) {
			return terminal(c.Colors).diagnostic(1, op, "jail already running: "+master, false)
		}
		if e != nil {
			return 1, e
		}
		defer guard.Close()
		if runtime.GOOS == "freebsd" {
			active, e := freebsd.MasterRunning(ctx, master)
			if e != nil {
				return 1, e
			}
			if active && action == 's' {
				return terminal(c.Colors).diagnostic(1, op, "jail already running: "+master, false)
			}
			if !active && action == 'k' {
				fmt.Printf("[00:00:00] Jail %s not running, but cleaning up anyway\n", master)
				fmt.Printf("[00:00:00] Stopping up to %d builders\n", cmp.Or(c.Workers, runtime.NumCPU()))
				fmt.Println("[00:00:00] Unmounting file systems")
				// Preserve verified lease recovery when a manual mount is
				// still present after its jail disappeared.
				if _, e := os.Lstat(filepath.Dir(c.MasterMount(master))); os.IsNotExist(e) {
					return 0, nil
				}
			}
		}
	}
	dir := filepath.Join(base, name)
	st, err := os.Lstat(dir)
	if action == 'c' {
		method := f.get('m')
		if jail && f.get('v') == "" && method != "null" && !strings.HasPrefix(method, "src=") && !strings.HasPrefix(method, "git") {
			return usageError(op, errors.New("specify a version with -v"))
		}
		if !os.IsNotExist(err) {
			if jail {
				return terminal(c.Colors).diagnostic(2, op, "jail already exists: "+name, false)
			}
			return terminal(c.Colors).diagnostic(2, op, "ports tree already exists: "+name, false)
		}
		if missingRoot {
			return terminal(c.Colors).diagnostic(64, op, "-m null requires -M to specify the existing jail root", false)
		}
		if remote {
			return forward(ctx, c, kind, args, false)
		}
		return createTree(ctx, c, f, base, name, jail)
	}
	// An absent registry entry does not imply that a builder has stopped.
	// Guard every delete, including the orphan cleanup path below.
	if jail && action == 'd' {
		release, e := guardJailDeletion(ctx, c.Data, name)
		if e != nil {
			return 1, e
		}
		defer release()
	}
	if err != nil || !st.IsDir() {
		if os.IsNotExist(err) {
			if !jail {
				return terminal(c.Colors).missingTree(op, name, false)
			}
			switch action {
			case 's':
				return terminal(c.Colors).diagnostic(1, op, "missing architecture metadata for jail "+name, false)
			case 'd':
				terminal(c.Colors).notice("[00:00:00]", c.Colors.Warn, "Warning", "Jail does not exist. Proceeding with cleanup.", false)
				if len(f['C']) > 0 {
					if !f.has('y') && !confirmDelete("Delete jail "+name+"?") {
						return 1, fmt.Errorf("deletion of %s %s cancelled", kind, name)
					}
				}
				if e := cleanJail(ctx, c, name, f['C']); e != nil {
					return 1, e
				}
				fmt.Printf("[00:00:00] Removing %s jail... done\n", name)
				return 0, nil
			case 'i', 'u', 'r':
				return terminal(c.Colors).missingJail(op, name)
			}
		}
		return 1, fmt.Errorf("no such %s: %s", kind, name)
	}
	if remote {
		return forward(ctx, c, kind, args, false)
	}
	mnt := field(dir, "mnt")
	method := field(dir, "method")
	if !filepath.IsAbs(mnt) || filepath.Clean(mnt) != mnt || mnt == "/" {
		return 1, errors.New("unsafe registered mountpoint")
	}
	if action == 'i' {
		return result(jailInfo(c, o, dir, f.has('p')))
	}
	if jail && (action == 's' || action == 'k') {
		b := buildOptions{Options: o}
		return result(freebsd.ManualJail(ctx, c, o, action == 's', b.jailHooks(ctx, c)))
	}
	busy := func() (int, error) {
		if jail && (action == 'u' || action == 'd') {
			return terminal(c.Colors).diagnostic(1, op, "jail is running: "+name, false)
		}
		return 1, fmt.Errorf("%s is in use", name)
	}
	regLock, err := lockDir(dir)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return busy()
	}
	if err != nil {
		return 1, err
	}
	defer regLock.Close()
	// Unregistering a null ports tree only removes this registry entry.
	// Local builds hold its shared lock. A jail in a different registry
	// can legitimately have a tree with the same name (often "default").
	unregisterTree := !jail && method == "null" && action == 'd'
	if runtime.GOOS == "freebsd" && !unregisterTree && !(jail && action == 'd') {
		data, err := exec.CommandContext(ctx, "/usr/sbin/jls", "-d", "name").Output()
		if err != nil {
			return 1, err
		}
		for _, active := range strings.Fields(string(data)) {
			if jail && strings.HasPrefix(active, name+"-") || !jail && strings.Contains("-"+active+"-", "-"+name+"-") {
				return busy()
			}
		}
	}
	switch action {
	case 'r':
		if !validName(f.get('r')) {
			return 64, errors.New("invalid new name")
		}
		if err := os.Rename(dir, filepath.Join(base, f.get('r'))); err != nil {
			return 1, err
		}
		terminal(c.Colors).notice("[00:00:00]", c.Colors.Warn, "Warning", "The packages, logs and filesystems have not been renamed.", false)
		return result(cleanJailData(ctx, c, name, []string{"cache"}, false))
	case 'd':
		if !f.has('y') && !confirmDelete("Delete "+kind+" "+name+"?") {
			return 1, fmt.Errorf("deletion of %s %s cancelled", kind, name)
		}
		if jail {
			if e := cleanJail(ctx, c, name, f['C']); e != nil {
				return 1, e
			}
		}
		if method != "null" && method != "none" && !f.has('k') {
			dataset, owned := ownedTree(c, dir, mnt, method)
			if !owned {
				terminal(c.Colors).notice("[00:00:00]", c.Colors.Warn, "Warning", "Cannot verify ownership, preserving "+mnt, false)
			} else if _, err := os.Lstat(mnt); !os.IsNotExist(err) || dataset != "" && dataset != "none" {
				if dataset == "none" {
					dataset = ""
				}
				tree := managedTree{path: mnt, dataset: dataset, shellJail: jail && field(dir, "managed") == ""}
				if err := tree.remove(ctx); err != nil {
					return 1, err
				}
			}
		}
		return result(os.RemoveAll(dir))
	case 'u':
		version, arch := field(dir, "version"), field(dir, "arch")
		if field(dir, "kernel") != "" && !f.has('K') {
			f['K'] = []string{field(dir, "kernel")}
		}
		if field(dir, "pkgbase") == "1" {
			f['B'] = []string{""}
		}
		switch {
		case jail && (method == "freebsdci" || strings.HasPrefix(method, "url=")):
			dataset, owned := ownedTree(c, dir, mnt, method)
			if !owned {
				return 1, fmt.Errorf("cannot verify ownership of %s", mnt)
			}
			if src := field(dir, "srcpath"); src != "" {
				f['S'] = []string{src}
			}
			err = replaceRelease(ctx, mnt, dataset, func(stage string) error {
				return populateJail(ctx, c, f, stage, method, version, arch)
			})
		case jail && method == "pkgbase":
			err = pkgbase(ctx, f, mnt, version, arch, method, true)
		case jail && sourceJail(method):
			err = updateSource(ctx, c, f, dir, mnt, method, arch)
		case !jail && (method == "null" || method == "none"):
			message(time.Now(), "Not updating portstree %q with method %s", name, method)
		case method == "null":
			return 1, errors.New("update imported directories at their source")
		case !jail && strings.HasPrefix(method, "git"):
			err = runTool(ctx, c.GitCommand, "-C", mnt, "pull", "--ff-only")
		case !jail && strings.HasPrefix(method, "svn"):
			err = runTool(ctx, c.SVNCommand, "update", mnt)
		case method == "portsnap":
			err = runTool(ctx, "portsnap", "-p", mnt, "fetch", "update")
		case jail && (method == "http" || method == "ftp" || method == "ftp-archive"):
			err = updateRelease(ctx, dir, mnt, version, arch, f.get('t'))
		default:
			return 1, fmt.Errorf("cannot update method %q in place", method)
		}
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, "timestamp"), []byte(fmt.Sprintln(time.Now().Unix())), 0644)
		}
		if err == nil && !jail {
			o.Tree = name
			err = buildOptions{Options: o}.hooks(ctx, c, "")("ports_update", 0, "done")
		}
		return result(err)
	}
	return usageError(kind, nil)
}

func createTree(ctx context.Context, c config.Settings, f flags, base, name string, jail bool) (code int, failure error) {
	start := time.Now()
	method, kind := "git+https", "ports"
	if jail {
		method, kind = "http", "jails"
	}
	method = cmp.Or(f.get('m'), method)
	if !jail && method == "none" {
		method = "null"
	}
	if strings.HasPrefix(method, "git") || strings.HasPrefix(method, "svn") {
		if f.has('U') {
			method = sourceMethod(method, f.get('U'))
		}
	}
	machine := runtime.GOARCH
	switch machine {
	case "arm64":
		machine = "arm64.aarch64"
	case "386":
		machine = "i386"
	}
	arch := cmp.Or(f.get('a'), machine)
	version := f.get('v')
	if jail {
		if e := checkSourceFlags(f, method); e != nil {
			return 64, e
		}
	}
	if jail && method == "null" {
		src := cmp.Or(f.get('S'), filepath.Join(f.get('M'), "usr/src"))
		v, err := sourceRelease(src)
		if err != nil {
			return 1, err
		}
		if v != "" {
			version = v
		}
	} else if jail && version == "" {
		switch {
		case strings.HasPrefix(method, "git"):
			version = "main"
		case strings.HasPrefix(method, "src="):
			version = "src"
		}
	}
	if jail && (!validBranch(version) || !validName(arch)) {
		return usageError("jail create", errors.New("specify a valid -v version and architecture"))
	}
	mnt := f.get('M')
	if method == "null" && !jail {
		if mnt == "" {
			return 1, errors.New("-m null requires -M to specify the existing ports tree")
		}
		if mnt == "/" {
			return terminal(c.Colors).diagnostic(1, "ports create", "cannot use / for -M", false)
		}
		if f.has('F') {
			return terminal(c.Colors).diagnostic(1, "ports create", "cannot use -F with -m null", false)
		}
	}
	if mnt == "" {
		mnt = filepath.Join(c.Base, kind, name)
	}
	mnt, err := filepath.Abs(mnt)
	if err != nil || mnt == "/" || strings.ContainsAny(mnt, "\r\n\t") {
		return 64, errors.New("invalid mountpoint")
	}
	meta := map[string]string{"method": method, "mnt": mnt, "timestamp": fmt.Sprint(start.Unix()), "created_fs": "0"}
	if jail {
		meta["version"] = version
		meta["arch"] = arch
		meta["pkgbase"] = "0"
		if f.has('B') {
			meta["pkgbase"] = "1"
		}
		if f.has('K') {
			meta["kernel"] = f.get('K')
		}
		if key, _, has := strings.Cut(method, "="); has && (key == "tar" || key == "pkgbase") {
			meta["method"] = key
		}
		if f.has('S') {
			src, e := filepath.Abs(f.get('S'))
			if e != nil {
				return 1, e
			}
			src, e = filepath.EvalSymlinks(src)
			if e != nil {
				return 1, e
			}
			if st, e := os.Stat(src); e != nil || !st.IsDir() || src == "/" {
				return 1, fmt.Errorf("invalid source directory %q", src)
			}
			meta["srcpath"] = src
		}
	}
	if method == "null" {
		mnt, err = filepath.EvalSymlinks(mnt)
		if err != nil || mnt == "/" {
			return 1, errors.New("invalid import directory")
		}
		meta["mnt"] = mnt
	} else {
		if jail && runtime.GOOS != "freebsd" {
			return 69, errors.New("jail creation requires FreeBSD")
		}
		if _, err = os.Lstat(mnt); !os.IsNotExist(err) {
			return 1, fmt.Errorf("destination already exists: %s", mnt)
		}
		dataset := f.get('f')
		if dataset == "" && c.Zpool != "" && !c.NoZFS {
			dataset = filepath.Join(c.Zpool, c.Zroot, kind, name)
		}
		if dataset != "" && dataset != "none" {
			for _, n := range strings.Split(dataset, "/") {
				if !validName(n) {
					return 64, errors.New("invalid dataset name")
				}
			}
			if !strings.Contains(dataset, "/") {
				return 64, errors.New("expected dataset below pool")
			}
			// -p also succeeds for an existing dataset. Use it only for
			// parents, so rollback can never destroy a preexisting dataset.
			if parent := filepath.Dir(dataset); strings.Contains(parent, "/") {
				if err = runTool(ctx, "/sbin/zfs", "create", "-p", parent); err != nil {
					return 1, err
				}
			}
			meta["fs"] = dataset
		}
		tree := managedTree{jail: jail}
		committed := false
		defer func() {
			if !committed && tree.dir != nil {
				if e := tree.remove(context.WithoutCancel(ctx)); e != nil {
					failure = errors.Join(failure, fmt.Errorf("cleaning up %s: %w", tree.path, e))
				}
			}
		}()
		if err = tree.create(ctx, mnt, meta["fs"]); err != nil {
			return 1, err
		}
		mnt = tree.path
		meta["mnt"] = mnt
		meta["created_fs"] = "1"
		meta["managed"] = mnt
		if !f.has('F') {
			if jail {
				err = populateJail(ctx, c, f, mnt, method, version, arch)
			} else {
				err = checkout(ctx, c, f, method, f.get('B'), mnt, false)
			}
			if err != nil {
				return 1, err
			}
		}
		if jail && sourceJail(method) && !f.has('F') {
			info, e := worldMetadata(ctx, c, mnt, method)
			if e != nil {
				return 1, e
			}
			for k, v := range info {
				meta[k] = v
			}
			version = meta["version"]
		}
		// Update before committing the registration so failures unwind the
		// installation together with its filesystem.
		if jail && !f.has('F') && autoUpdateRelease(method, version) {
			if err = updateRelease(ctx, "", mnt, version, arch, ""); err != nil {
				return 1, err
			}
		}
		if !f.has('F') {
			if err = checkTree(mnt, jail); err != nil {
				return 1, err
			}
		}
		if code, e := register(base, name, meta); e != nil {
			return code, e
		}
		committed = true
	}
	if method == "null" {
		if jail {
			if st, e := os.Stat(filepath.Join(mnt, "etc/login.conf")); e != nil || !st.Mode().IsRegular() {
				return 1, fmt.Errorf("%s must be populated by installworld (missing etc/login.conf)", mnt)
			}
		} else if st, e := os.Stat(mnt); e != nil || !st.IsDir() {
			return 1, errors.New("invalid ports tree")
		}
		if code, e := register(base, name, meta); e != nil {
			return code, e
		}
	}
	if jail {
		message(start, "Jail %s %s %s is ready to be used", name, version, arch)
	} else {
		message(start, "Imported ports tree %q from %s", name, mnt)
	}
	return 0, nil
}
func checkTree(mnt string, jail bool) error {
	check := "Mk/bsd.port.mk"
	if jail {
		check = "usr/bin/make"
	}
	_, err := os.Stat(filepath.Join(mnt, check))
	return err
}
func sourceMethod(method, url string) string {
	kind, _, _ := strings.Cut(method, "+")
	protocol, _, explicit := strings.Cut(url, "://")
	if !explicit {
		if filepath.IsAbs(url) {
			protocol = "file"
		} else if strings.Contains(url, ":") {
			protocol = "ssh"
		} else {
			return method
		}
	}
	if protocol == kind {
		return kind
	}
	if protocol == "svn+ssh" {
		return protocol
	}
	return kind + "+" + protocol
}

func sourceURL(c config.Settings, method, override string, jail bool) (string, error) {
	kind, protocol, ok := strings.Cut(method, "+")
	if !ok {
		protocol = kind
	}
	if protocol == "ssh" && kind == "svn" {
		protocol = "svn+ssh"
	}
	switch protocol {
	case "http", "https", "ssh", "svn+ssh", "file", "git", "svn":
	default:
		return "", fmt.Errorf("unknown source method %q", method)
	}
	if override != "" {
		return override, nil
	}
	host := c.GitPortsURL
	if jail {
		host = c.GitBaseURL
	}
	if kind == "svn" {
		host = strings.TrimSuffix(c.SVNHost, "/")
		if jail {
			host += "/base"
		} else {
			host += "/ports"
		}
	}
	if strings.Contains(host, "://") {
		return host, nil
	}
	if protocol == "ssh" && strings.HasPrefix(host, "git.FreeBSD.org/") && c.GitSSHUser != "" {
		host = c.GitSSHUser + "@" + host
	}
	return protocol + "://" + host, nil
}

func checkout(ctx context.Context, c config.Settings, f flags, method, branch, dest string, jail bool) error {
	if method == "portsnap" {
		return runTool(ctx, "portsnap", "-p", dest, "fetch", "extract")
	}
	url, err := sourceURL(c, method, f.get('U'), jail)
	if err != nil {
		return err
	}
	switch strings.Split(method, "+")[0] {
	case "git":
		args := []string{"clone"}
		if !f.has('D') {
			args = append(args, "--depth", "1")
		}
		if branch != "" {
			args = append(args, "-b", branch)
		}
		return runTool(ctx, c.GitCommand, append(args, "--", url, dest)...)
	case "svn":
		args := []string{"checkout"}
		if c.PreserveTimestamp {
			args = append(args, "--config-option", "config:miscellany:use-commit-times=yes")
		}
		if branch == "" {
			branch = "head"
		}
		if branch != "none" {
			url = strings.TrimSuffix(url, "/") + "/" + branch
		}
		return runTool(ctx, c.SVNCommand, append(args, "--", url, dest)...)
	}
	return fmt.Errorf("unknown checkout method %q", method)
}
func populateJail(ctx context.Context, c config.Settings, f flags, mnt, method, version, arch string) error {
	switch {
	case method == "pkgbase" || strings.HasPrefix(method, "pkgbase="):
		return pkgbase(ctx, f, mnt, version, arch, method, false)
	case strings.HasPrefix(method, "tar="):
		path := strings.TrimPrefix(method, "tar=")
		return runTool(ctx, "/usr/bin/tar", "-xf", path, "-C", mnt)
	case method == "http" || method == "ftp" || method == "ftp-archive" || method == "freebsdci" || strings.HasPrefix(method, "url="):
		machine, cpu := freebsd.Arch(arch)
		host := strings.TrimRight(c.FreeBSDHost, "/")
		kind := "releases"
		if strings.Contains(version, "STABLE") || strings.Contains(version, "CURRENT") {
			kind = "snapshots"
		}
		root := fmt.Sprintf("%s/%s/%s/%s/%s", host, kind, machine, cpu, version)
		if method == "ftp-archive" {
			root = fmt.Sprintf("https://archive.freebsd.org/old-releases/%s/%s/%s", machine, cpu, version)
		}
		if method == "freebsdci" {
			root = fmt.Sprintf("https://artifact.ci.freebsd.org/snapshot/%s/latest_tested/%s/%s", version, machine, cpu)
		}
		if strings.HasPrefix(method, "url=") {
			root = strings.TrimRight(strings.TrimPrefix(method, "url="), "/")
		}
		return release(ctx, mnt, root, releaseSets(c, f))
	case strings.HasPrefix(method, "src=") || method == "src" || strings.HasPrefix(method, "git") || strings.HasPrefix(method, "svn"):
		src := f.get('S')
		if strings.HasPrefix(method, "src=") {
			src = strings.TrimPrefix(method, "src=")
		}
		if strings.HasPrefix(method, "git") || strings.HasPrefix(method, "svn") {
			src = filepath.Join(mnt, "usr/src")
			if err := os.MkdirAll(src, 0755); err != nil {
				return err
			}
			if err := checkout(ctx, c, f, method, version, src, true); err != nil {
				return err
			}
			f['b'] = []string{""}
		}
		if src == "" {
			src = "/usr/src"
		}
		return sourceWorld(ctx, c, f, src, mnt, arch)
	}
	return fmt.Errorf("unknown jail method %q", method)
}

func releaseSets(c config.Settings, f flags) []string {
	sets := []string{"base.txz", "games.txz"}
	if !c.NoSrc && !f.has('S') {
		sets = append(sets, "src.txz")
	}
	for _, item := range c.ExtraDists {
		sets = append(sets, item+".txz")
	}
	if !c.NoLib32 {
		sets = append(sets, "lib32.txz")
	}
	if f.has('K') {
		sets = append(sets, "kernel.txz")
	}
	return sets
}

func release(ctx context.Context, mnt, url string, sets []string) error {
	dir, err := os.MkdirTemp("", "poudriere-release-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	fetch := func(name string) error {
		return runTool(ctx, "/usr/bin/fetch", "-o", filepath.Join(dir, name), url+"/"+name)
	}
	if err = fetch("MANIFEST"); err != nil {
		return err
	}
	manifest := field(dir, "MANIFEST")
	seen := map[string]bool{}
	for _, name := range sets {
		if !validName(name) {
			return fmt.Errorf("invalid distribution name %q", name)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		var sum string
		for line := range strings.Lines(manifest) {
			parts := strings.Fields(line)
			if len(parts) >= 2 && parts[0] == name {
				sum = parts[1]
				break
			}
		}
		if name != "base.txz" && sum == "" {
			continue
		}
		if len(sum) != 64 {
			return fmt.Errorf("missing valid checksum for %s", name)
		}
		if err = fetch(name); err != nil {
			return err
		}
		path := filepath.Join(dir, name)
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, file)
		file.Close()
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", h.Sum(nil)) != sum {
			return fmt.Errorf("%s checksum mismatch", name)
		}
		if err = runTool(ctx, "/usr/bin/tar", "-xf", path, "-C", mnt); err != nil {
			return err
		}
	}
	return nil
}
