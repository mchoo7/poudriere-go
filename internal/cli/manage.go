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
	name := cmp.Or(f.get('p'), "default")
	reg := "ports"
	if jail {
		reg = "jails"
		name = f.get('j')
		o.Jail = name
	}
	if action != 'l' && jail && name == "" {
		return usageError(kind, errors.New("Missing: JAILNAME"))
	}
	if action != 'l' && !validName(name) {
		return usageError(kind, errors.New("missing or invalid name"))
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
		return terminal(c.Colors).diagnostic(2, kind, "1679", "No such ports tree "+o.Tree, false)
	}
	remote := action != 'i' && unprivileged
	if remote && jail && action != 'c' && action != 'u' {
		if action == 'd' && absent(c.Registry, reg, name) {
			terminal(c.Colors).notice("[00:00:00]", c.Colors.Warn, "Warning", "Jail does not exist. Proceeding with cleanup.", false)
		}
		return forward(ctx, c, kind, args, false)
	}
	if !remote && action != 'i' {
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
				return terminal(c.Colors).diagnostic(1, kind, "jail_start:167", "jail already running: "+master, false)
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
			return terminal(c.Colors).diagnostic(1, kind, "jail_start:167", "jail already running: "+master, false)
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
				return terminal(c.Colors).diagnostic(1, kind, "jail_start:167", "jail already running: "+master, false)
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
			return usageError(kind, errors.New("Missing: VERSION"))
		}
		if !os.IsNotExist(err) {
			if jail {
				return terminal(c.Colors).diagnostic(2, "jail", "1646", "The jail "+name+" already exists", false)
			}
			return terminal(c.Colors).diagnostic(2, "ports", "229", "The ports tree, "+name+", already exists", false)
		}
		if remote {
			return forward(ctx, c, kind, args, false)
		}
		return createTree(ctx, c, f, base, name, jail)
	}
	if err != nil || !st.IsDir() {
		if os.IsNotExist(err) {
			if !jail {
				loc := map[byte]string{'d': "332", 'u': "366"}
				return terminal(c.Colors).diagnostic(2, "ports", loc[action], "No such ports tree "+name, false)
			}
			switch action {
			case 's':
				return terminal(c.Colors).diagnostic(1, "jail", "jail_start:24", "Missing arch metadata for jail", false)
			case 'd':
				terminal(c.Colors).notice("[00:00:00]", c.Colors.Warn, "Warning", "Jail does not exist. Proceeding with cleanup.", false)
				if len(f['C']) > 0 {
					if !f.has('y') && !confirm("Delete jail "+name+"?") {
						return 0, nil
					}
					if e := cleanJail(ctx, c, name, f['C']); e != nil {
						return 1, e
					}
				}
				fmt.Printf("[00:00:00] Removing %s jail... done\n", name)
				return 0, nil
			case 'i', 'u', 'r':
				loc := map[byte]string{'i': "info_jail:9", 'u': "1706", 'r': "rename_jail:4"}
				return terminal(c.Colors).diagnostic(1, "jail", loc[action], "No such jail: "+name, false)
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
		if jail && action == 'u' {
			return terminal(c.Colors).diagnostic(1, kind, "1709", "Unable to update jail "+name+": it is running", false)
		}
		if jail && action == 'd' {
			return terminal(c.Colors).diagnostic(1, kind, "delete_jail:8", "Unable to delete jail "+name+": it is running", false)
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
	if runtime.GOOS == "freebsd" && !unregisterTree {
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
		return result(os.Rename(dir, filepath.Join(base, f.get('r'))))
	case 'd':
		if !f.has('y') && !confirm("Delete "+kind+" "+name+"?") {
			return 0, nil
		}
		if jail {
			if e := cleanJail(ctx, c, name, f['C']); e != nil {
				return 1, e
			}
		}
		// Imported data is never owned by this registration. A legacy registry
		// can point anywhere, including a live host source or ports checkout.
		if method != "null" && !f.has('k') && field(dir, "managed") == mnt {
			if err := removeManaged(ctx, mnt, field(dir, "fs")); err != nil {
				return 1, err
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
		case jail && method == "pkgbase":
			err = pkgbase(ctx, f, mnt, version, arch, method, true)
		case jail && sourceJail(method):
			err = updateSource(ctx, c, f, dir, mnt, method, arch)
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

func removeManaged(ctx context.Context, path, dataset string) error {
	real, err := filepath.EvalSymlinks(path)
	if err != nil || real != path || path == "/" {
		return fmt.Errorf("refusing to remove %q", path)
	}
	if dataset != "" && dataset != "none" {
		out, err := exec.CommandContext(ctx, "/sbin/zfs", "get", "-H", "-o", "value", "mountpoint", dataset).Output()
		if err != nil || strings.TrimSpace(string(out)) != path {
			return errors.New("dataset mountpoint changed")
		}
		return runTool(ctx, "/sbin/zfs", "destroy", dataset)
	}
	if runtime.GOOS == "freebsd" {
		mounts, err := exec.CommandContext(ctx, "/sbin/mount", "-p").Output()
		if err != nil {
			return err
		}
		for line := range strings.Lines(string(mounts)) {
			cols := strings.Fields(line)
			if len(cols) > 1 && (cols[1] == path || strings.HasPrefix(cols[1], path+"/")) {
				return errors.New("mounts remain in " + path)
			}
		}
		if e := runTool(ctx, "/bin/chflags", "-R", "-P", "0", path); e != nil {
			return e
		}
	}
	return os.RemoveAll(path)
}

func createTree(ctx context.Context, c config.Settings, f flags, base, name string, jail bool) (int, error) {
	start := time.Now()
	method, kind := "git+https", "ports"
	if jail {
		method, kind = "http", "jails"
	}
	method = cmp.Or(f.get('m'), method)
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
	if jail && version == "" {
		switch {
		case method == "null":
			if f.get('M') == "" {
				return terminal(c.Colors).diagnostic(64, "jail", "create_jail:12", "Must set -M to path of jail to use", false)
			}
			data, e := os.ReadFile(filepath.Join(f.get('M'), "bin/freebsd-version"))
			if e != nil {
				return 1, e
			}
			match := regexp.MustCompile(`(?m)^USERLAND_VERSION="([0-9A-Za-z.+_-]+)"`).FindSubmatch(data)
			if match != nil {
				version = string(match[1])
			}
		case strings.HasPrefix(method, "git"):
			version = "main"
		case strings.HasPrefix(method, "src="):
			version = "src"
		}
	}
	if jail && (!validBranch(version) || !validName(arch)) {
		return usageError("jail", errors.New("specify a valid -v version and architecture"))
	}
	mnt := f.get('M')
	if method == "null" && !jail {
		if mnt == "/" {
			return terminal(c.Colors).diagnostic(1, "ports", "245", "Cannot use / for -M", false)
		}
		if f.has('F') {
			return terminal(c.Colors).diagnostic(1, "ports", "247", "Cannot use -F with -m null", false)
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
			meta["srcpath"] = f.get('S')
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
			if err = runTool(ctx, "/sbin/zfs", "create", "-o", "mountpoint="+mnt, dataset); err != nil {
				return 1, err
			}
			meta["fs"] = dataset
		} else {
			if err = os.MkdirAll(filepath.Dir(mnt), 0755); err != nil {
				return 1, err
			}
			if err = os.Mkdir(mnt, 0755); err != nil {
				return 1, err
			}
		}
		committed := false
		defer func() {
			if !committed {
				if e := removeManaged(context.WithoutCancel(ctx), mnt, dataset); e != nil {
					fmt.Fprintln(os.Stderr, e)
				}
			}
		}()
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
		// Leave a managed tree intact after registration.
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
			if err = checkTree(mnt, true); err != nil {
				return 1, err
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
		return release(ctx, mnt, root, cpu, c.NoLib32, f.has('K'))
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

func release(ctx context.Context, mnt, url, arch string, noLib32, kernel bool) error {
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
	sets := []string{"base.txz"}
	if !noLib32 {
		sets = append(sets, "lib32.txz")
	}
	if kernel {
		sets = append(sets, "kernel.txz")
	}
	for _, name := range sets {
		var sum string
		for line := range strings.Lines(manifest) {
			parts := strings.Fields(line)
			if len(parts) >= 2 && parts[0] == name {
				sum = parts[1]
				break
			}
		}
		if name == "lib32.txz" && (sum == "" || arch != "amd64") {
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
