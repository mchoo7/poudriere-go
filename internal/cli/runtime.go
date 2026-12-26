package cli

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"poudriere/internal/config"
)

func inherit(name, cmd string) bool {
	switch name {
	case "ASSERT_CONTINUE", "MALLOC_CONF":
		return true
	case "MAKEOBJDIRPREFIX":
		return cmd == "jail"
	case "POUDRIERE_INTERACTIVE_NO_INSTALL":
		return cmd == "bulk" || cmd == "testport"
	case "FETCH_BIND_ADDRESS", "SSL_", "NO_PROXY", "no_proxy":
		return cmd == "ports" || cmd == "jail"
	}
	if strings.HasPrefix(name, "FP_") {
		return true
	}
	if cmd == "ports" || cmd == "jail" {
		for _, prefix := range []string{"FTP_", "ftp_", "HTTP_", "http_", "SSH_"} {
			if strings.HasPrefix(name, prefix) {
				return true
			}
		}
	}
	return false
}

func (c invocation) environment() []string {
	var env []string
	seen := map[string]bool{}
	trace := false
	put := func(key, val string) {
		if !seen[key] {
			seen[key] = true
			env = append(env, key+"="+val)
			if trace {
				switch key {
				case "PATH":
					fmt.Fprintln(os.Stderr, "Setting PATH=${LIBEXECPREFIX}:${PATH}")
				case "SAVED_TERM":
					fmt.Fprintln(os.Stderr, "Setting SAVED_TERM=${TERM}")
				default:
					fmt.Fprintln(os.Stderr, "Inheriting", key)
				}
			}
		}
	}
	for _, s := range c.Defaults {
		k, v, assigned := strings.Cut(s, "=")
		if !assigned {
			v = os.Getenv(k)
		}
		put(k, v)
	}
	// -s, -N and -A diagnostics were emitted at their position in argv.
	trace = c.Verbose == 3
	if c.traceExit {
		put("SETX_EXIT", "1")
	}
	if c.debug {
		put("USE_DEBUG", "yes")
	}
	prefix := filepath.Dir(config.DefaultEtc)
	if exe, err := os.Executable(); err == nil && filepath.Base(filepath.Dir(exe)) == "bin" {
		prefix = filepath.Dir(filepath.Dir(exe))
	}
	script := filepath.Join(prefix, "share", "poudriere")
	libexec := filepath.Join(prefix, "libexec", "poudriere")
	put("SCRIPTPREFIX", script)
	put("SCRIPTPATH", filepath.Join(script, c.command+".sh"))
	put("SCRIPTNAME", c.command+".sh")
	if c.Etc != "" {
		put("POUDRIERE_ETC", c.Etc)
	}
	put("LIBEXECPREFIX", libexec)
	put("PATH", libexec+":/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/sbin:/usr/local/bin:"+os.Getenv("PATH"))
	put("POUDRIERE_VERSION", version)
	put("POUDRIERE_NAME", packageName)
	put("POUDRIERE_PKGNAME", packageName+"-"+version)
	if exe, err := os.Executable(); err == nil {
		put("POUDRIEREPATH", exe)
	}
	put("VERBOSE", strconv.Itoa(c.Verbose))
	switch c.command {
	case "bulk", "testport", "options":
		put("SAVED_TERM", os.Getenv("TERM"))
	}
	exported := os.Environ()
	slices.Sort(exported)
	for _, s := range exported {
		k, v, _ := strings.Cut(s, "=")
		if inherit(k, c.command) {
			put(k, v)
		}
	}
	for _, k := range strings.Fields(os.Getenv("POUDRIERE_ENV_INHERIT")) {
		put(k, os.Getenv(k))
	}
	return env
}

// api is explicitly a local shell interface. Only the caller's program and
// trusted configuration are evaluated. No port metadata is interpolated.
func api(ctx context.Context, o config.Options, args []string) (int, error) {
	base := o.Etc
	if base == "" {
		base = config.DefaultEtc
	}
	base, err := filepath.Abs(base)
	if err != nil {
		return 1, err
	}
	paths, err := o.Files()
	if err != nil {
		return 1, err
	}
	argv := append(append(o.ShellArgs(apiShell), strconv.Itoa(len(paths))), paths...)
	cmd := exec.CommandContext(ctx, "/bin/sh", append(argv, args...)...)
	cmd.Env = append([]string{"PATH=/usr/bin:/bin:/usr/sbin:/sbin:/usr/local/sbin:/usr/local/bin"}, o.Defaults...)
	cmd.Env = append(cmd.Env, "POUDRIERE_ETC="+base, "POUDRIERED="+base+"/poudriere.d")
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return commandResult(cmd.Run())
}
