package freebsd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"

	"poudriere/internal/config"
	"poudriere/internal/engine"
)

// The same lease and verified teardown work for long-lived and transient
// jails. Keep manual leases outside the worker crash recovery scan.
func ManualJail(ctx context.Context, c config.Settings, o config.Options, start bool, hooks JailHooks) error {
	p, err := RegisteredPool(o, c, 1)
	if err != nil {
		return err
	}
	defer p.Close()
	l := p.layout
	if !start {
		// A killed coordinator can leave a reference and builder jails,
		// including their .m links. Reap only unlocked, matching leases.
		if err = p.Recover(ctx); err != nil {
			return err
		}
	}
	l.Manual = o.Master()
	l.jailHooks = hooks
	l.Query = true
	link := c.MasterMount(l.Manual)
	l.Work = filepath.Dir(link)
	if start {
		if err = os.MkdirAll(l.Work, 0700); err != nil {
			return err
		}
	}
	d, err := realDir(l.Work)
	if err != nil && !os.IsNotExist(err) || err == nil && d != l.Work {
		return fmt.Errorf("invalid manual jail directory %q", l.Work)
	}
	dirs, err := os.ReadDir(l.Work)
	if err != nil && (start || !os.IsNotExist(err)) {
		return err
	}
	if start {
		if len(dirs) > 0 {
			return fmt.Errorf("jail %s already exists", l.Manual)
		}
		p.names[0] = l.Manual
		return p.withJail(ctx, 1, func(string) error { return nil })
	}
	if len(dirs) == 0 {
		if active, err := MasterRunning(ctx, l.Manual); err != nil || !active {
			return err
		}
	}
	if len(dirs) == 2 && dirs[1].Name() == "ref" && dirs[1].Type()&os.ModeSymlink != 0 {
		dirs = dirs[:1]
	}
	if len(dirs) != 1 || !dirs[0].IsDir() || !workID.MatchString(dirs[0].Name()) {
		return fmt.Errorf("no managed jail %s", l.Manual)
	}
	if hooks != nil {
		root := filepath.Join(l.Work, dirs[0].Name(), "root")
		if d, e := realDir(root); e != nil || d != root {
			return errors.New("invalid jail mount")
		}
		if target, e := os.Readlink(link); e == nil && target == root {
			root = link
		}
		if err = hooks(root)("jail", 0, "stop"); err != nil {
			return err
		}
	}
	if err = p.Recover(ctx); err != nil {
		return err
	}
	return os.Remove(l.Work)
}

// A base.txz jail only has the pkg bootstrap stub. Install the static tool
// inside the disposable jail. Never execute or unpack repository data on
// the supervisor's filesystem.
func (p *Pool) bootstrap(ctx context.Context, name string, out io.Writer) error {
	if p.layout == nil {
		return nil
	}
	repo, err := os.OpenRoot(p.layout.Packages)
	if err != nil {
		return err
	}
	defer repo.Close()
	path := "Latest/pkg.pkg"
	if _, err = repo.Stat(path); os.IsNotExist(err) {
		paths, e := os.ReadDir(filepath.Join(p.layout.Packages, "All"))
		if e != nil && !os.IsNotExist(e) {
			return e
		}
		path = ""
		for _, entry := range paths {
			if pkgName.MatchString(entry.Name()) {
				path = "All/" + entry.Name()
				break
			}
		}
		if path == "" {
			return nil
		}
	} else if err != nil {
		return err
	}
	return p.cmd(ctx, out, out, jexec, name, "/usr/bin/tar", "-xpf", "/packages/"+path, "-C", "/", "*/pkg-static")
}

var pkgName = regexp.MustCompile(`^pkg(-devel)?-[0-9].*\.pkg$`)

// Install into an isolated copy. Once the jail and its mounts have been
// torn down, copy the filesystem (including the package database) out.
func (p *Pool) ImageTemplate(path string) { p.layout.Base = path; p.layout.Dataset = "" }

func (p *Pool) InstallImage(ctx context.Context, root string, names []string) error {
	if _, err := p.LatestRepository(); err != nil {
		return err
	}
	p.layout.Query = true
	p.layout.ExportRoot = root
	return p.withJail(ctx, 1, func(j string) error {
		if err := p.bootstrap(ctx, j, os.Stderr); err != nil {
			return err
		}
		args := []string{j, "/usr/local/sbin/pkg-static", "-o", "REPOS_DIR=/tmp/repos", "install", "-y", "--"}
		return p.cmd(ctx, os.Stdout, os.Stderr, jexec, append(args, names...)...)
	})
}

func (p *Pool) LoadOptions(o config.Options, registry string) error {
	if p.layout == nil {
		return nil
	}
	_, path, err := o.PortSettings(registry)
	if err == nil && path != "" {
		p.layout.Options, err = realDir(path)
	}
	return err
}

func (p *Pool) Repo(ctx context.Context) error { return p.BuildRepo(ctx, nil) }

func (p *Pool) BuildRepo(ctx context.Context, hook engine.Hook) error {
	cfg := config.Settings{}
	packages := "/packages"
	if p.layout != nil {
		cfg = p.layout.Settings
		packages = p.layout.Packages
	}
	if hook != nil {
		from := "no"
		if cfg.RepoFromHost {
			from = "yes"
		}
		if e := hook("pkgrepo", 0, "sign", packages, cfg.SigningKey, from, cfg.RepoMeta); e != nil {
			return e
		}
	}
	if err := p.createCatalogue(ctx, cfg, packages); err != nil {
		return err
	}
	if p.layout != nil {
		return signBootstrap(ctx, cfg, packages)
	}
	return nil
}

func (p *Pool) createCatalogue(ctx context.Context, cfg config.Settings, packages string) error {
	// Key files are always used inside the private signing jail. Host
	// mode is for unsigned catalogues and external signing commands.
	host := cfg.RepoFromHost && cfg.SigningKey == ""
	args := append([]string{"repo"}, strings.Fields(cfg.RepoFlags)...)
	if cfg.Hash {
		args = append(args, "--hash", "--symlink")
	}
	if cfg.ListFiles {
		args = append(args, "--list-files")
	}
	files := map[string]string{}
	if cfg.RepoMeta != "" {
		meta := cfg.RepoMeta
		if !host {
			files["tmp/pkgmeta"] = meta
			meta = "/tmp/pkgmeta"
		}
		args = append(args, "-m", meta)
	}
	if host {
		// pkg skips paths whose final component begins with a dot.
		// Our staging generation is named .real_<build>.
		args = append(args, ".")
	} else {
		args = append(args, "/packages")
	}
	if cfg.SigningKey != "" {
		kind, path := signingKey(cfg.SigningKey)
		files["tmp/repo.key"] = path
		key := "/tmp/repo.key"
		if kind != "rsa" {
			key = kind + ":" + key
		}
		args = append(args, key)
	} else if cfg.SigningCommand != "" {
		args = append(args, "signing_command:")
		args = append(args, strings.Fields(cfg.SigningCommand)...)
	}
	if host {
		cmd := exec.CommandContext(ctx, "/usr/local/sbin/pkg-static", args...)
		cmd.Dir, cmd.Stdout, cmd.Stderr = packages, os.Stdout, os.Stderr
		return cmd.Run()
	}
	worker := *p
	if p.layout != nil {
		l := *p.layout
		l.RepoFiles = files
		worker.layout = &l
	}
	return worker.withJail(ctx, 1, func(j string) error {
		if err := worker.bootstrap(ctx, j, os.Stderr); err != nil {
			return err
		}
		return worker.cmd(ctx, os.Stdout, os.Stderr, jexec, append([]string{j, "/usr/local/sbin/pkg-static"}, args...)...)
	})
}
