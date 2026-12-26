package cli

import (
	"context"
	"embed"
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/config"
)

//go:embed usage.txt
var usage string

const globalOptions = "Ade:EhNs:vxX"

// Match src/bin/poudriere.in.
const version = "3.4.99"
const packageName = "poudriere-git"

type invocation struct {
	config.Options

	debug, traceExit bool
	badEtc           error
	diagnostics      []string
	command          string
	args             []string
}

// getopts consumes short options up to the first operand. A value may
// immediately follow an option, including in a cluster (e.g. -vve/etc).
func getopts(args []string, spec string, set func(byte, string) error) ([]string, error) {
	for len(args) > 0 && len(args[0]) > 1 && args[0][0] == '-' {
		cluster := args[0][1:]
		args = args[1:]
		if cluster == "-" {
			break
		}
		if spec == globalOptions && cluster == "-help" {
			return nil, flag.ErrHelp
		}
		for cluster != "" {
			k := cluster[0]
			cluster = cluster[1:]
			i := strings.IndexByte(spec, k)
			if i < 0 || k == ':' {
				return nil, fmt.Errorf("Illegal option -%c", k)
			}
			value := ""
			if i+1 < len(spec) && spec[i+1] == ':' {
				if cluster != "" {
					value, cluster = cluster, ""
				} else if len(args) > 0 {
					value, args = args[0], args[1:]
				} else {
					return nil, fmt.Errorf("No arg for -%c option", k)
				}
			}
			if err := set(k, value); err != nil {
				return nil, err
			}
		}
	}
	return args, nil
}

func parse(args []string) (invocation, error) {
	var c invocation
	c.Etc = os.Getenv("POUDRIERE_ETC")
	c.Verbose, _ = strconv.Atoi(os.Getenv("VERBOSE"))
	defaults := map[string]bool{}
	add := func(setting string) {
		k, _, assigned := strings.Cut(setting, "=")
		if defaults[k] {
			return
		}
		defaults[k] = true
		c.Defaults = append(c.Defaults, setting)
		if c.Verbose == 3 {
			if assigned {
				c.diagnostics = append(c.diagnostics, "Setting "+setting)
			} else {
				c.diagnostics = append(c.diagnostics, "Inheriting "+k)
			}
		}
	}
	rest, err := getopts(args, globalOptions, func(k byte, v string) error {
		switch k {
		case 'A':
			add("FORCE_COLORS=1")
		case 'd':
			c.debug = true
		case 'e':
			c.Etc = v
			if st, e := os.Stat(v); c.badEtc == nil && (e != nil || !st.IsDir()) {
				c.badEtc = fmt.Errorf("Error: argument '%s' not a directory", v)
			}
		case 'E':
			c.Errexit = true
		case 'h':
			return flag.ErrHelp
		case 'N':
			add("USE_COLORS=no")
		case 's':
			add(v)
		case 'v':
			c.Verbose++
		case 'x':
			c.Trace = true
		case 'X':
			c.Trace = true
			c.traceExit = true
		}
		return nil
	})
	if err == nil && len(rest) > 0 {
		c.command, c.args = rest[0], rest[1:]
		if c.command == "jails" {
			c.command = "jail"
		}
	}
	c.Command = c.command
	return c, err
}

func Run(ctx context.Context, args []string) (code int, failure error) {
	c, err := parse(args)
	builders := os.Getenv("POUDRIERE_NATIVE_BUILDERS")
	for _, line := range c.diagnostics {
		fmt.Fprintln(os.Stderr, line)
	}
	if c.badEtc != nil {
		fmt.Println(c.badEtc)
		return 1, nil
	}
	if errors.Is(err, flag.ErrHelp) {
		fmt.Print(usage)
		return 0, nil
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	switch c.command {
	case "web":
		return console(ctx, c.Options, c.args)
	case "version":
		fmt.Println(packageName + "-" + version)
		return 0, nil
	case "", "help":
		fmt.Print(usage)
		return 1, nil
	case "api", "audit", "bulk", "distclean", "daemon", "image", "jail", "foreachport", "logclean", "ports", "options", "pkgclean", "queue", "repo", "status", "testport":
	default:
		fmt.Printf("Unknown command '%s'\n", c.command)
		fmt.Print(usage)
		return 1, nil
	}
	c.Defaults = c.environment()
	if c.command != "api" && (c.debug || c.Verbose >= 3) {
		started := time.Now()
		defer func() {
			if c.Verbose >= 3 {
				prefix := "[" + build.Duration(int(time.Since(started).Seconds())) + "]"
				if c.command == "status" || c.command == "queue" {
					prefix = "=>>"
				}
				fmt.Fprintf(os.Stderr, "%s [%d] Dev: Jobs: \n", prefix, os.Getpid())
			}
			if c.debug {
				fmt.Fprintln(os.Stderr, "Exiting with status", code)
			}
		}()
	}
	if len(c.args) == 0 && c.command != "daemon" {
		if text, e := helpFiles.ReadFile("help/" + c.command + ".txt"); e == nil {
			fmt.Print(string(text))
			return 64, nil
		}
	}
	// Configuration is validated before the normal diagnostic formatting
	// is initialized in the original CLI.
	defer func() {
		var exit config.ShellError
		var missing config.MissingConfig
		switch {
		case errors.As(failure, &exit):
			code, failure = exit.ExitCode(), nil
		case errors.As(failure, &missing):
			fmt.Fprintf(os.Stderr, "=>> \x1b[0;0mError:\x1b[0;0m /usr/local/share/poudriere/%s.sh:include_poudriere_confs:71:%s\x1b[0;0m\n", c.command, missing)
			code, failure = 1, nil
		}
	}()
	for _, setting := range c.Defaults {
		key, _, _ := strings.Cut(setting, "=")
		if !config.ValidVariable(key) {
			fmt.Fprintf(os.Stderr, "export: %s: bad variable name\n", key)
			return 2, nil
		}
	}
	if value := os.Getenv("UMASK"); value != "" {
		mask, e := strconv.ParseUint(value, 8, 9)
		if e != nil {
			return 1, e
		}
		old := syscall.Umask(int(mask))
		defer syscall.Umask(old)
	}
	switch c.command {
	case "bulk", "testport", "repo":
		if builders == "" {
			builders = "auto"
		}
		return native(ctx, c.Options, c.command, c.args, strings.Split(builders, ","))
	case "status":
		return status(c.Options, c.args)
	case "jail", "ports":
		return manage(ctx, c.Options, c.command, c.args, needsDaemon())
	case "queue":
		return queue(ctx, c.Options, c.args)
	case "daemon":
		return daemon(ctx, c.Options, c.args)
	case "api":
		return api(ctx, c.Options, c.args)
	case "audit":
		return audit(ctx, c.Options, c.args)
	case "options":
		return options(ctx, c.Options, c.args)
	case "foreachport":
		return foreach(ctx, c.Options, c.args)
	case "image":
		return imageCommand(ctx, c.Options, c.args)
	case "logclean", "pkgclean", "distclean":
		return clean(ctx, c.Options, c.command, c.args)
	}
	return 64, fmt.Errorf("unknown command %s", c.command)
}

//go:embed help/*.txt
var helpFiles embed.FS

func optionError(err error) bool {
	return err != nil && (strings.HasPrefix(err.Error(), "Illegal option -") || strings.HasPrefix(err.Error(), "No arg for -"))
}

func usageError(kind string, err error) (int, error) {
	if optionError(err) && (kind == "jail" || kind == "image") {
		fmt.Println("Unknown flag '?'")
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, err)
	}
	b, _ := helpFiles.ReadFile("help/" + kind + ".txt")
	fmt.Print(string(b))
	return 64, nil
}

type flags map[byte][]string

func (f flags) has(k byte) bool { return len(f[k]) > 0 }
func (f flags) get(k byte) string {
	v := f[k]
	if len(v) == 0 {
		return ""
	}
	return v[len(v)-1]
}
func parseFlags(args []string, spec string) (flags, []string, error) {
	f := flags{}
	rest, err := getopts(args, spec, func(k byte, v string) error { f[k] = append(f[k], v); return nil })
	return f, rest, err
}

type terminal config.Colors

func (ui terminal) notice(prefix, color, label, message string, dry bool) {
	prefix = color + prefix + " " + ui.Reset
	if dry {
		prefix += color + ui.Dry + "[Dry Run]" + ui.Reset + " " + ui.Reset
	}
	fmt.Fprintf(os.Stderr, "%s%s%s:%s %s%s\n", prefix, color, label, ui.Reset, message, ui.Reset)
}

// Preserve the diagnostic identifiers printed by the reference CLI.
func (ui terminal) diagnostic(status int, cmd, location, message string, dry bool) (int, error) {
	prefix := "[00:00:00]"
	if cmd == "queue" {
		prefix = "=>>"
	}
	ui.notice(prefix, ui.Error, "Error", fmt.Sprintf("/usr/local/share/poudriere/%s.sh:%s:%s", cmd, location, message), dry)
	return status, nil
}

func (ui terminal) requireJail(cmd string, dry bool) (int, error) {
	line := map[string]string{"bulk": "233", "testport": "182", "pkgclean": "150", "repo": "86", "audit": "71"}
	return ui.diagnostic(1, cmd, line[cmd], "Don't know on which jail to run please specify -j", dry)
}

func (ui terminal) missingJail(cmd, name string) (int, error) {
	return ui.missingJailAt(cmd, name, false)
}
func (ui terminal) missingJailAt(cmd, name string, dry bool) (int, error) {
	line := map[string]string{"bulk": "149", "testport": "109", "repo": "53", "audit": "52", "options": "95", "foreachport": "64", "pkgclean": "86"}
	return ui.diagnostic(1, cmd, line[cmd], "No such jail: "+name, dry)
}
func (ui terminal) missingTree(cmd, name string, dry bool) (int, error) {
	line := map[string]string{"bulk": "178", "testport": "142", "repo": "68", "pkgclean": "117", "foreachport": "83", "options": "111"}
	sep := ": "
	if cmd == "bulk" || cmd == "testport" {
		sep = " "
	}
	return ui.diagnostic(2, cmd, line[cmd], "No such ports tree"+sep+name, dry)
}

func absent(dir string, kind, name string) bool {
	_, err := os.Stat(filepath.Join(dir, kind, name))
	return os.IsNotExist(err)
}
