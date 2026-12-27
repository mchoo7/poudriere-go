// Package freebsd manages isolated build workers and their repositories.
package freebsd

import (
	"bytes"
	"context"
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
	"poudriere/internal/engine"
)

type command func(context.Context, io.Writer, io.Writer, string, ...string) error
type Pool struct {
	outputs                                          *Repository
	freezeReference                                  func(context.Context) error
	checks                                           *libraryChecks
	dirtyPorts                                       map[string]bool
	LogDir, Version, GitHash, GitDirty               string
	Hook                                             engine.Hook
	reference                                        string
	registrations                                    []*os.File
	buildUser                                        string
	Interactive                                      int
	Selectors                                        config.Options
	selected                                         []string
	copyTree                                         func(context.Context, string, string) error
	tasks                                            map[string]engine.Task
	Testport                                         bool
	OriginalOnly, TryBroken, KeepGoing, CustomPrefix bool
	SaveWork, WorkFormat                             string
	Limits                                           config.Limits
	names                                            []string
	builders                                         []*builder
	reuseBuilders                                    bool
	cmd, sessionCmd                                  command
	layout                                           *Layout
}

func NewPool(names []string) (*Pool, error) {
	if runtime.GOOS != "freebsd" {
		return nil, errors.New("native builders require FreeBSD")
	}
	p, err := newPool(names, runCommand(false))
	if err != nil {
		return nil, err
	}
	p.sessionCmd = runCommand(true)
	return p, nil
}

func runCommand(newSession bool) command {
	return func(ctx context.Context, out, stderr io.Writer, path string, args ...string) error {
		c := exec.CommandContext(ctx, path, args...)
		if newSession {
			c.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		}
		c.Env = []string{"PATH=/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin", "HOME=/root"}
		c.Stdout = out
		c.Stderr = stderr
		c.WaitDelay = 5 * time.Second
		return c.Run()
	}
}

var jailName = regexp.MustCompile(`^[A-Za-z][A-Za-z0-9_-]*$`)

func newPool(names []string, cmd command) (*Pool, error) {
	seen := map[string]bool{}
	if len(names) == 0 {
		return nil, errors.New("empty builder list")
	}
	for _, name := range names {
		if seen[name] || !jailName.MatchString(name) {
			return nil, fmt.Errorf("duplicate or invalid jail name %q", name)
		}
		seen[name] = true
	}
	return &Pool{names: names, cmd: cmd, sessionCmd: cmd, copyTree: CopyTree}, nil
}

const (
	jail  = "/usr/sbin/jail"
	jexec = "/usr/sbin/jexec"
	jls   = "/usr/sbin/jls"
)

var masterWorker = regexp.MustCompile(`^job-[0-9]+(-n)?$`)

// MasterRunning recognizes the original engine's reference jail, network
// twin and builders. Those processes do not take the Go repository lock.
func MasterRunning(ctx context.Context, master string) (bool, error) {
	return masterRunning(ctx, master, runCommand(false))
}

func masterRunning(ctx context.Context, master string, cmd command) (bool, error) {
	var list bytes.Buffer
	if err := cmd(ctx, &list, os.Stderr, jls, "-d", "name"); err != nil {
		return false, fmt.Errorf("listing jails: %w", err)
	}
	for _, name := range strings.Fields(list.String()) {
		suffix, match := strings.CutPrefix(name, master+"-")
		if name == master || match && (suffix == "n" || masterWorker.MatchString(suffix)) {
			return true, nil
		}
	}
	return false, nil
}

// withJail only tears down a jail that this call successfully created.
// Cancellation of a package must not cancel the subsequent cleanup.
func (p *Pool) withJail(ctx context.Context, id int, fn func(string) error) (err error) {
	name := p.names[id-1]
	if err = ctx.Err(); err != nil {
		return
	}
	var list bytes.Buffer
	if err = p.cmd(ctx, &list, os.Stderr, jls, "-d", "name"); err != nil {
		return fmt.Errorf("%w: listing jails: %w", engine.ErrBuilder, err)
	}
	for _, item := range strings.Fields(list.String()) {
		if name == item {
			return fmt.Errorf("%w: %s already running", engine.ErrBuilder, name)
		}
	}
	if p.layout != nil {
		if p.Hook != nil && p.layout.Task != nil && p.layout.RemoteConfig == nil {
			// One-off workers, including the testport target, expose the
			// same numbered path to hooks as resident workers.
			p.layout.mountLink = p.builderMount(id)
			return p.isolated(ctx, name, func(j string) error {
				return p.runBuilder(id, p.layout.workerRoot, func() error { return fn(j) })
			})
		}
		return p.isolated(ctx, name, fn)
	}
	start, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if err = p.cmd(start, os.Stderr, os.Stderr, jail, "-c", name); err != nil {
		return fmt.Errorf("%w: starting %s: %w", engine.ErrBuilder, name, err)
	}
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 2*time.Minute)
		defer stop()
		if e := p.cmd(cleanup, os.Stderr, os.Stderr, jail, "-r", name); e != nil {
			err = errors.Join(err, fmt.Errorf("%w: stopping %s: %w", engine.ErrBuilder, name, e))
		}
	}()
	return fn(name)
}

func (p *Pool) make(ctx context.Context, name, origin string, out, stderr io.Writer, targets ...string) error {
	path, flavor, _ := strings.Cut(origin, "@")
	tree := "/usr/ports"
	if p.layout != nil && strings.Contains(path, "/") {
		if t, ok := p.layout.locate(path); ok {
			tree = t.target
		}
	}
	return p.makeAt(ctx, name, tree, path, flavor, out, stderr, targets...)
}

func (p *Pool) limitArgs(args []string) []string {
	if p.Limits.Files == "" && p.Limits.MemoryBytes == "" {
		return args
	}
	args = append(args, "/usr/bin/limits")
	if p.Limits.MemoryBytes != "" {
		args = append(args, "-v", p.Limits.MemoryBytes)
	}
	if p.Limits.Files != "" {
		args = append(args, "-n", p.Limits.Files)
	}
	return args
}

func (p *Pool) makeAt(ctx context.Context, name, tree, path, flavor string, out, stderr io.Writer, targets ...string) error {
	args := []string{name}
	home := "/root"
	if p.buildUser != "" {
		args = []string{"-U", p.buildUser, name}
		home = "/wrkdirs"
	}
	if len(targets) > 0 && targets[0] != "-V" {
		args = p.limitArgs(args)
	}
	args = append(args, "/usr/bin/env", "-i", "HOME="+home, "PATH=/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin")
	if p.layout != nil && !p.layout.Settings.NoPackageBuilding {
		args = append(args, "PACKAGE_BUILDING=yes")
	}
	if p.layout != nil && p.layout.Arch != "" {
		machine, cpu := Arch(p.layout.Arch)
		args = append(args, "UNAME_m="+machine, "UNAME_p="+cpu, "MACHINE="+machine, "MACHINE_ARCH="+cpu)
	}
	if p.layout != nil && p.layout.Settings.Versionless && len(targets) > 0 && targets[len(targets)-1] == "package" {
		args = append(args, "PKG_NO_VERSION_FOR_DEPS=1")
	}
	args = append(args, "/usr/bin/make", "-C", tree+"/"+path, "BATCH=yes", "PACKAGES=/packages", "WRKDIRPREFIX=/wrkdirs", "USE_PACKAGE_DEPENDS_ONLY=yes")
	if p.layout != nil {
		if c := p.layout.Settings; c.CacheDir != "" {
			args = append(args, "WITH_CCACHE_BUILD=yes", "CCACHE_DIR="+cachePath(c))
			if c.CacheStatic != "" {
				args = append(args, "NO_CCACHE_DEPEND=1", "CCACHE_WRAPPER_PATH="+c.CachePrefix+"/libexec/ccache")
			}
		}
		if p.OriginalOnly {
			args = append(args, "MASTER_SITE_BACKUP=")
		}
		if p.TryBroken {
			args = append(args, "TRYBROKEN=yes")
		}
		args = append(args, "DISTDIR=/distfiles", "PORTSDIR=/usr/ports")
		var overlays []string
		for _, t := range p.layout.Overlays {
			overlays = append(overlays, t.target)
		}
		if len(overlays) > 0 {
			args = append(args, "OVERLAYS="+strings.Join(overlays, " "))
		}
	}
	if flavor != "" {
		args = append(args, "FLAVOR="+flavor)
	}
	return p.cmd(ctx, out, stderr, jexec, append(args, targets...)...)
}

func (p *Pool) Build(ctx context.Context, id int, t engine.Task, out io.Writer) error {
	base := t.Package
	if i := strings.LastIndexByte(base, '-'); i >= 0 {
		base = base[:i]
	}
	if p.layout != nil {
		local := *p
		layout := *p.layout
		local.layout = &layout
		p = &local
		p.Limits = p.Limits.ForPackage(base)
		if p.checks != nil && p.checks.pending[t.Package] {
			if err := p.inspectLibraries(ctx, id, t, out); err != nil {
				return err
			}
		}
		if p.canFetch(t) {
			if e := p.remotePackage(ctx, id, t, out); e == nil {
				return engine.ErrFetched
			} else if errors.Is(e, engine.ErrBuilder) || ctx.Err() != nil {
				return e
			} else {
				fmt.Fprintf(out, "Package fetch: %s. Building from source.\n", e)
			}
		}
		if err := engine.SetPhase(ctx, "fetch"); err != nil {
			return err
		}
		cleanup, e := p.fetch(ctx, id, t, out)
		defer cleanup()
		if e != nil {
			return &engine.PhaseFailure{Phase: "fetch", Err: e}
		}
		p.layout.Task = &t
		for _, pattern := range p.Limits.Network {
			if match, _ := filepath.Match(pattern, base); match {
				fmt.Fprintf(out, "Allowing network access for %s\n", base)
				p.layout.Network = true
				break
			}
		}
		if t.Test && p.Testport && p.Interactive != 0 {
			if e := p.prepareInteractive(id); e != nil {
				return e
			}
		}
	}
	// Keep the first nonfatal QA error separate until the jail has
	// stopped and its packages have been collected successfully.
	var qa *engine.PhaseFailure
	recordQA := func(phase string, err error) {
		if qa == nil {
			qa = &engine.PhaseFailure{Phase: phase, Err: err}
		}
	}
	err := p.withBuilder(ctx, id, func(name string) (ret error) {
		if p.SaveWork != "" {
			defer func() {
				result := ret
				if result == nil && qa != nil {
					result = qa
				}
				if ctx.Err() == nil && p.shouldSave(t, result) {
					if e := p.archive(ctx, name, t, out); e != nil {
						fmt.Fprintln(out, "Could not save WRKDIR:", e)
					}
				}
			}()
		}
		displayOrigin, displayPkg := t.Display()
		fmt.Fprintf(out, "Building %s (%s) in %s\n", displayOrigin, displayPkg, name)
		if p.layout != nil {
			fmt.Fprintf(out, "build started at %s\npackage name: %s\nBuilder Id: %02d\nPoudriere version: %s\n", time.Now().Format(time.RFC3339), displayPkg, id, p.Version)
			if err := p.builderFailpoint(ctx, t, out, false); err != nil {
				return err
			}
			if p.Testport && t.Test && p.layout.Settings.Portlint {
				if e := p.portlint(ctx, t); e != nil {
					return errors.Join(engine.ErrBuilder, e)
				}
			}
		}
		if err := engine.SetPhase(ctx, "building"); err != nil {
			return err
		}
		if err := p.bootstrap(ctx, name, out); err != nil {
			return err
		}
		phases := []string{"package"}
		var vars []string
		if p.layout != nil {
			if p.layout.Settings.NonReproducible {
				vars = append(vars, "PKG_NOTES+=build_timestamp built_by", "PKG_NOTE_build_timestamp="+time.Now().UTC().Format(time.RFC3339), "PKG_NOTE_built_by="+p.Version)
			}
			if p.GitHash != "" {
				vars = append(vars, "PKG_NOTES+=ports_top_git_hash ports_top_checkout_unclean", "PKG_NOTE_ports_top_git_hash="+p.GitHash, "PKG_NOTE_ports_top_checkout_unclean="+p.GitDirty)
				fmt.Fprintf(out, "Ports top last git commit: %s\nPorts top unclean checkout: %s\n", p.GitHash, p.GitDirty)
			}
			if p.dirtyPorts != nil {
				port, _, _ := strings.Cut(t.Origin, "@")
				state := "no"
				if !p.layout.Settings.DirtyCheck {
					state = "unknown"
				} else if p.dirtyPorts[port] {
					state = "yes"
				}
				vars = append(vars, "PKG_NOTES+=port_checkout_unclean", "PKG_NOTE_port_checkout_unclean="+state)
				fmt.Fprintln(out, "Port dir unclean checkout:", state)
			}
		}
		prefix := t.Prefix
		if t.Test {
			phases = []string{"stage", "stage-qa", "check-plist", "package"}
			vars = append(vars, "DEVELOPER_MODE=yes")
			if p.CustomPrefix {
				prefix = "/prefix-" + strings.NewReplacer(",", "_", "+", "_").Replace(t.Package)
				vars = append(vars, "PREFIX="+prefix)
				// The prefix directory itself belongs to the test harness.
				// Create it before taking the leftovers baseline.
				if p.layout != nil {
					if err := p.cmd(ctx, out, out, jexec, name, "/bin/mkdir", "-p", prefix); err != nil {
						return err
					}
				}
			}
		}
		native := p.layout != nil && t.Prefix != ""
		nonroot := native && p.Limits.User != "" && !t.NeedRoot
		if native {
			fmt.Fprintln(out, "PREFIX="+prefix)
			limits := append(p.limitArgs([]string{name}), "/bin/sh", "-c", "ulimit -a")
			if err := p.cmd(ctx, out, out, jexec, limits...); err != nil {
				return err
			}
			if !t.Test {
				phases = []string{"stage", "package"}
			}
			phases = append([]string{"check-sanity", "pkg-depends", "fetch-depends", "fetch", "checksum", "extract-depends", "extract", "patch-depends", "patch", "build-depends", "lib-depends", "configure", "build", "run-depends"}, phases...)
		}
		if nonroot {
			if err := p.prepareUser(ctx, name, out); err != nil {
				return &engine.PhaseFailure{Phase: "depends", Err: err}
			}
			fmt.Fprintf(out, "Building as %s\n", p.Limits.User)
		}
		var before footprint
		allow := p.Limits.AllowJobs
		for _, pattern := range p.Limits.JobPackages {
			if match, _ := filepath.Match(pattern, base); match {
				allow = true
				break
			}
		}
		if !allow {
			vars = append(vars, "DISABLE_MAKE_JOBS=yes")
		}
		for _, phase := range phases {
			if err := engine.SetPhase(ctx, phase); err != nil {
				return err
			}
			// Fetch and checksum run as root and may create directories in
			// WRKDIRPREFIX after the build account was prepared.
			if nonroot && phase == "extract" {
				if e := p.cmd(ctx, out, out, jexec, name, "/usr/sbin/chown", "-R", p.Limits.User+":"+p.Limits.Group, "/wrkdirs"); e != nil {
					return &engine.PhaseFailure{Phase: phase, Err: e}
				}
			}
			if native && t.Test && p.Interactive == 0 && (phase == "configure" || phase == "stage") {
				var e error
				before, e = p.layout.footprint(ctx)
				if e != nil {
					return &engine.PhaseFailure{Phase: "pre" + phase, Err: e}
				}
			}
			flags := vars
			if t.Test && (phase == "check-sanity" || phase == "patch" || phase == "stage-qa" || phase == "check-plist") {
				flags = append(flags, "DEVELOPER=1")
			}
			if native {
				p.buildUser = ""
				if !strings.HasSuffix(phase, "-depends") {
					if t.Test {
						flags = append(flags, "STRICT_DEPENDS=yes")
					} else {
						flags = append(flags, "NO_DEPENDS=yes")
					}
					if nonroot && phase != "fetch" && phase != "checksum" {
						p.buildUser = p.Limits.User
						flags = append(flags, "INSTALL_AS_USER=yes")
					}
				}
				fmt.Fprintf(out, "=======================<phase: %-15s>========================\n", phase)
			}
			if err := p.phase(ctx, name, t.Origin, out, append(flags, phase)); err != nil {
				if p.KeepGoing && (phase == "check-plist" || phase == "stage-qa") {
					fmt.Fprintf(out, "Error: %s failures detected: %v\n", phase, err)
					recordQA(phase, err)
					continue
				}
				return &engine.PhaseFailure{Phase: phase, Err: err}
			}
			if before != nil && (phase == "build" || phase == "stage") {
				after, e := p.layout.footprint(ctx)
				if e != nil {
					return &engine.PhaseFailure{Phase: phase, Err: e}
				}
				if e = before.comparePhase(after, out, phase); e != nil {
					if !p.KeepGoing {
						return &engine.PhaseFailure{Phase: phase + "_fs_violation", Err: e}
					}
					recordQA(phase+"_fs_violation", e)
				}
				before = after
			}
		}
		if t.Test && (p.Testport || p.layout != nil) && (t.Prefix != "" || p.Interactive != 0) {
			if err := p.checkInstall(ctx, name, t, out); err != nil {
				return err
			}
			if before != nil {
				after, err := p.layout.footprint(ctx)
				if err != nil {
					return &engine.PhaseFailure{Phase: "leftovers", Err: err}
				}
				if err = before.compare(after, out); err != nil {
					if !p.KeepGoing {
						return &engine.PhaseFailure{Phase: "leftovers", Err: err}
					}
					recordQA("leftovers", err)
				}
			}
		}
		p.captureManifests(ctx, name, t)
		return nil
	})
	if err == nil && qa == nil && p.layout != nil {
		// At build_port_done the package has already been collected.
		// The lost completion still blocks reverse dependencies.
		err = p.builderFailpoint(ctx, t, out, true)
	}
	if err != nil || qa == nil {
		return err
	}
	qa.PackageReady = !p.Testport
	return qa
}

// Exercise the normal failure path without killing the coordinator.
// A failpoint before the first phase loses just that job. An abrupt
// exit after package creation also invalidates the builder's completion.
func (p *Pool) builderFailpoint(ctx context.Context, t engine.Task, out io.Writer, finished bool) error {
	for _, key := range []string{"sete", "trap", "err", "exit"} {
		if (key == "exit") != finished || !matchesBase(p.layout.Settings.Failpoints[key], t.Package) {
			continue
		}
		phase := "crashed"
		if key == "sete" {
			phase = "starting"
		} else if finished {
			phase = "build_port_done"
		}
		reason := fmt.Sprintf("build_pkg: FP_BUILD_PKG_%s_PKGNAME match on %s", strings.ToUpper(key), t.Package)
		if err := engine.SetPhase(ctx, "crashed:"+key+":"+reason); err != nil {
			return err
		}
		fmt.Fprintln(out, "build crashed:", reason)
		return &engine.PhaseFailure{Phase: phase, Err: errors.New(reason)}
	}
	return nil
}
