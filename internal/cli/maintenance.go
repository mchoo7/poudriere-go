package cli

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/config"
	"poudriere/internal/freebsd"
)

func message(start time.Time, format string, args ...any) {
	fmt.Printf("[%s] %s\n", build.Duration(int(time.Since(start).Seconds())), fmt.Sprintf(format, args...))
}

// Both repo and pkgclean check All/*.* before deciding whether to queue.
func hasPackages(dir string) (bool, error) {
	all, err := os.Open(filepath.Join(dir, "All"))
	// An imported atomic repository may only have the generation link.
	if os.IsNotExist(err) {
		all, err = os.Open(filepath.Join(dir, ".latest", "All"))
	}
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer all.Close()
	for {
		names, err := all.Readdirnames(128)
		for _, name := range names {
			if !strings.HasPrefix(name, ".") && strings.Contains(name, ".") {
				return true, nil
			}
		}
		if err == io.EOF {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
}

func audit(ctx context.Context, o config.Options, args []string) (int, error) {
	start := time.Now()
	o.Tree = "default"
	o.ImplicitTree = true
	_, err := getopts(args, "j:p:z:", func(k byte, v string) error {
		if !build.Valid(v) {
			return fmt.Errorf("invalid -%c %q", k, v)
		}
		switch k {
		case 'j':
			o.Jail = v
		case 'p':
			o.Tree = v
			o.ImplicitTree = false
		case 'z':
			o.Set = v
		}
		return nil
	})
	if optionError(err) {
		return usageError("audit", err)
	}
	if err != nil {
		return 64, err
	}
	c, err := o.Load()
	if err != nil {
		return 1, err
	}
	if o.Jail == "" {
		return terminal(c.Colors).requireJail("audit", false)
	}
	if _, err = os.Stat(filepath.Join(c.Registry, "jails", o.Jail)); err != nil {
		return terminal(c.Colors).missingJail("audit", o.Jail)
	}
	packages := c.PackageDir(o.Master())
	present, err := hasPackages(packages)
	if err != nil {
		return 1, err
	}
	if !present {
		message(start, "No packages exist for %s", o.Master())
		return 0, nil
	}
	if runtime.GOOS != "freebsd" {
		return 69, errors.New("pkg audit requires FreeBSD")
	}
	message(start, "Auditing for jail '%s'", o.Master())
	cmd := exec.CommandContext(ctx, "/usr/sbin/pkg", "audit", "-d", packages)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return commandResult(cmd.Run())
}

func commandResult(err error) (int, error) {
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode(), nil
	}
	return result(err)
}

func optionDir(parts ...string) string {
	var name string
	for _, part := range parts {
		if part != "" {
			name += part + "-"
		}
	}
	return name + "options"
}

// The original options command is intentionally interactive on the host.
// Use make only on the FreeBSD host and only in the configured ports tree.
func options(ctx context.Context, o config.Options, args []string) (int, error) {
	start := time.Now()
	var arch, explicitTree, db, target string
	var lists []string
	recurse := true
	o.Tree = "default"
	o.ImplicitTree = true
	rest, err := getopts(args, "a:cCj:f:o:p:nrsz:", func(k byte, v string) error {
		switch k {
		case 'a', 'j', 'o', 'p', 'z':
			if !build.Valid(v) {
				return fmt.Errorf("invalid -%c %q", k, v)
			}
			switch k {
			case 'a':
				arch = v
			case 'j':
				o.Jail = v
			case 'o':
				db = v
			case 'p':
				o.Tree, explicitTree = v, v
				o.ImplicitTree = false
			case 'z':
				o.Set = v
			}
		case 'f':
			lists = append(lists, v)
		case 'n':
			recurse = false
		default:
			if target != "" {
				return errors.New("only one of -c, -C, -r or -s can be used")
			}
			target = map[byte]string{'c': "config", 'C': "config-conditional", 'r': "rmconfig", 's': "showconfig"}[k]
		}
		return nil
	})
	if optionError(err) {
		return usageError("options", err)
	}
	if err != nil {
		return 64, err
	}
	if runtime.GOOS != "freebsd" {
		return 69, errors.New("ports options require FreeBSD make")
	}
	if target == "" {
		target = "config-conditional"
	}
	c, err := o.Load()
	if err != nil {
		return 1, err
	}
	if o.Jail != "" {
		value, err := os.ReadFile(filepath.Join(c.Registry, "jails", o.Jail, "arch"))
		if err != nil {
			return terminal(c.Colors).missingJail("options", o.Jail)
		}
		jailArch := strings.TrimSpace(string(value))
		if arch != "" && arch != jailArch && !strings.HasSuffix(jailArch, "."+arch) {
			return 1, fmt.Errorf("jail %s and architecture %s not compatible", o.Jail, arch)
		}
		arch = jailArch
	}
	if explicitTree != "" && absent(c.Registry, "ports", o.Tree) {
		return terminal(c.Colors).missingTree("options", o.Tree, false)
	}
	tree, err := freebsd.PortsDir(c.Registry, o.Tree)
	if err != nil {
		return 2, err
	}
	if db == "" {
		db = optionDir(o.Jail, explicitTree, o.Set)
	}
	db = filepath.Join(c.Registry, db)
	var dialog string
	if strings.HasPrefix(target, "config") {
		for _, name := range []string{"/usr/local/bin/portconfig", "/usr/local/bin/dialog4ports"} {
			if _, err := os.Stat(name); err == nil {
				dialog = name
				break
			}
		}
		if dialog == "" {
			return terminal(c.Colors).diagnostic(1, "options", "170", "You must have ports-mgmt/dialog4ports or ports-mgmt/portconfig installed on the host to use this command.", false)
		}
	}
	if len(lists)+len(rest) == 0 {
		return terminal(c.Colors).diagnostic(64, "options", "read_packages_from_params:5", "No packages specified", false)
	}
	if len(lists) > 0 && len(rest) > 0 {
		return terminal(c.Colors).diagnostic(64, "options", "read_packages_from_params:16", "command line arguments and list of ports cannot be used at the same time", false)
	}
	b := buildOptions{}
	for _, path := range lists {
		if err := b.list(path); err != nil {
			return terminal(c.Colors).diagnostic(64, "options", "read_packages_from_params:9", "No such list of packages: "+path, false)
		}
	}
	origins := append(b.Origins, rest...)
	if err = os.MkdirAll(db, 0755); err != nil {
		return 1, err
	}
	message(start, "Working on options directory: %s", db)
	message(start, "Using ports from: %s", tree)
	makeConf, _, err := o.PortSettings(c.Registry)
	if err != nil {
		return 1, err
	}
	tmp, err := os.MkdirTemp("", "poudriere-options-")
	if err != nil {
		return 1, err
	}
	defer os.RemoveAll(tmp)
	conf := filepath.Join(tmp, "make.conf")
	if err = os.WriteFile(conf, makeConf, 0600); err != nil {
		return 1, err
	}
	env := []string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/sbin:/usr/local/bin", "TERM=" + os.Getenv("TERM"), "PORTSDIR=" + tree, "__MAKE_CONF=" + conf, "MAKE_OBJDIR_CHECK_WRITABLE=0"}
	if arch != "" {
		machine, cpu, found := strings.Cut(arch, ".")
		if !found {
			cpu = machine
		}
		env = append(env, "MACHINE="+machine, "MACHINE_ARCH="+cpu, "ARCH="+cpu)
	}
	var features bytes.Buffer
	query := exec.CommandContext(ctx, "/usr/bin/make", "-C", tree+"/ports-mgmt/pkg", "-V", "${PORTS_FEATURES}")
	query.Env = env
	query.Stdout = &features
	if query.Run() == nil {
		supported := strings.Fields(features.String())
		if data, _ := os.ReadFile(tree + "/Mk/bsd.options.mk"); bytes.Contains(data, []byte("SELECTED_OPTIONS")) {
			supported = append(supported, "SELECTED_OPTIONS")
		}
		if len(supported) > 0 {
			message(start, "Ports supports: %s", strings.Join(supported, " "))
		}
	}
	for _, spec := range origins {
		if !freebsd.ValidOrigin(spec) {
			return 1, fmt.Errorf("invalid origin %q", spec)
		}
		origin, flavor, _ := strings.Cut(spec, "@")
		path := filepath.Join(tree, origin)
		if resolved, e := filepath.EvalSymlinks(path); e != nil || !strings.HasPrefix(resolved, tree+"/") {
			return 1, fmt.Errorf("No such port: %s", origin)
		}
		targets := []string{target}
		if recurse {
			targets = append(targets, strings.TrimSuffix(target, "-conditional")+"-recursive")
		}
		for i, t := range targets {
			argv := []string{"PORT_DBDIR=" + db, "PORTSDIR=" + tree, "-C", path, t}
			if i > 0 {
				argv = append(argv, "PKG_BIN=/usr/local/sbin/pkg-static", "DIALOG4PORTS="+dialog, "LOCALBASE=/nonexistent")
			}
			cmd := exec.CommandContext(ctx, "/usr/bin/make", argv...)
			cmd.Env = env
			if flavor != "" && flavor != "-" {
				cmd.Env = append(cmd.Env, "FLAVOR="+flavor)
			}
			cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
			if err = cmd.Run(); err != nil {
				return commandResult(err)
			}
			if t == "showconfig" || t == "config-conditional" {
				message(start, "Re-run 'poudriere options' with the -c flag to modify the options.")
			}
		}
	}
	return 0, nil
}
