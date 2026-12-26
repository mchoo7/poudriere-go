package freebsd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"poudriere/internal/engine"
)

// Advanced interactive builds use the same ownership lease as jail -s.
// Only transfer ownership to the operator once installation succeeds.
func (p *Pool) prepareInteractive(id int) error {
	if p.layout == nil {
		return errors.New("interactive builds require a registered jail")
	}
	if p.Interactive != 2 {
		return nil
	}
	l := p.layout
	l.Manual = p.Selectors.Master()
	l.Work = filepath.Dir(l.Settings.MasterMount(l.Manual))
	if err := os.MkdirAll(l.Work, 0700); err != nil {
		return err
	}
	if real, e := realDir(l.Work); e != nil || real != l.Work {
		return errors.New("unsafe manual jail directory")
	}
	entries, e := os.ReadDir(l.Work)
	if e != nil {
		return e
	}
	if len(entries) > 0 {
		return fmt.Errorf("jail %s already exists", l.Manual)
	}
	p.names = slices.Clone(p.names)
	p.names[id-1] = l.Manual
	return nil
}

func (p *Pool) enter(ctx context.Context, j string) error {
	shell := "/bin/sh"
	if p.layout != nil && p.layout.Settings.InteractiveShell != "" && p.layout.Settings.InteractiveShell != "sh" {
		shell = p.layout.Settings.InteractiveShell
	}
	if p.Interactive == 2 {
		fmt.Printf("Jail %s left running. Enter with jexec %s %s\n", j, j, shell)
		fmt.Printf("Stop with poudriere jail -k -j %s -p %s", p.Selectors.Jail, p.Selectors.Tree)
		if p.Selectors.Set != "" {
			fmt.Print(" -z ", p.Selectors.Set)
		}
		fmt.Println()
		return nil
	}
	cmd := exec.CommandContext(ctx, jexec, "-l", j, shell)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = os.Stdin, os.Stdout, os.Stderr
	return cmd.Run()
}

func (p *Pool) install(ctx context.Context, j string, pkgs []string, out io.Writer) error {
	for _, pkg := range pkgs {
		if err := p.cmd(ctx, out, out, jexec, j, "/usr/local/sbin/pkg-static", "add", "-f", "/packages/All/"+pkg+".pkg"); err != nil {
			return fmt.Errorf("install %s: %w", pkg, err)
		}
	}
	return nil
}

// Keep the testport package inside the build jail. A successful test
// includes installation, a checksum check and deinstallation.
func (p *Pool) checkInstall(ctx context.Context, j string, t engine.Task, out io.Writer) error {
	phase := func(name string, run func(context.Context, io.Writer) error) error {
		if err := engine.SetPhase(ctx, name); err != nil {
			return err
		}
		fmt.Fprintf(out, "=======================<phase: %-15s>========================\n", name)
		if err := p.boundedPhase(ctx, name, out, run); err != nil {
			return &engine.PhaseFailure{Phase: name, Err: err}
		}
		return nil
	}
	if p.Interactive == 0 || os.Getenv("POUDRIERE_INTERACTIVE_NO_INSTALL") == "" {
		if err := phase("install", func(ctx context.Context, w io.Writer) error {
			// Testing pkg itself starts without an installed pkg-static.
			// Extract it inside the jail, as the ports framework does.
			if pkgName.MatchString(t.Package + ".pkg") {
				if err := p.cmd(ctx, w, w, jexec, j, "/usr/bin/tar", "-xpf", "/packages/All/"+t.Package+".pkg", "-C", "/", "*/pkg-static"); err != nil {
					return err
				}
			}
			return p.install(ctx, j, t.Archives(), w)
		}); err != nil {
			return err
		}
	}
	if p.Interactive != 0 {
		return p.enter(ctx, j)
	}
	if err := phase("check", func(ctx context.Context, w io.Writer) error {
		for _, pkg := range t.Archives() {
			if err := p.cmd(ctx, w, w, jexec, j, "/usr/local/sbin/pkg-static", "check", "-s", pkg); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		return err
	}
	return phase("deinstall", func(ctx context.Context, w io.Writer) error {
		args := []string{j, "/usr/local/sbin/pkg-static", "delete", "-fy"}
		return p.cmd(ctx, w, w, jexec, append(args, t.Archives()...)...)
	})
}

func (p *Pool) EnterBulk(ctx context.Context) error {
	if err := p.prepareInteractive(1); err != nil {
		return err
	}
	p.layout.Query = true
	return p.withJail(ctx, 1, func(j string) error {
		if os.Getenv("POUDRIERE_INTERACTIVE_NO_INSTALL") == "" {
			if err := p.bootstrap(ctx, j, os.Stderr); err != nil {
				return err
			}
			for _, name := range p.selected {
				task := p.tasks[name]
				if task.Ignore != "" || strings.HasPrefix(task.Origin, "ports-mgmt/pkg") {
					continue
				}
				if err := p.install(ctx, j, task.Archives(), os.Stdout); err != nil {
					return err
				}
			}
		}
		return p.enter(ctx, j)
	})
}
