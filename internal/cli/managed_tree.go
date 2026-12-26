package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"poudriere/internal/config"
)

// During creation, keep the identity of both the new directory and the
// filesystem installed on it. Never infer ownership from a jail name.
type managedTree struct {
	path, dataset string
	dir, root     os.FileInfo
	jail          bool
	shellJail     bool // the shell marks a newly installed ZFS jail with @clean
}

func (t *managedTree) create(ctx context.Context, path, dataset string) error {
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0755); err != nil {
		return err
	}
	// Resolve a symlinked BASEFS once, before creating the leaf. A later
	// change to that symlink must not redirect installation or rollback.
	parent, err := filepath.EvalSymlinks(parent)
	if err != nil {
		return err
	}
	t.path = filepath.Join(parent, filepath.Base(path))
	if err = os.Mkdir(t.path, 0755); err != nil {
		return err
	}
	t.dir, err = os.Lstat(t.path)
	if err != nil {
		return err
	}
	if dataset == "" {
		t.root = t.dir
		return nil
	}
	// Separate creation from mounting so a failed mount cannot leave an
	// unregistered dataset. Never claim a dataset that already existed.
	if err = runTool(context.WithoutCancel(ctx), "/sbin/zfs", "create", "-u", "-o", "mountpoint="+t.path, dataset); err != nil {
		return err
	}
	t.dataset = dataset
	if err = runTool(ctx, "/sbin/zfs", "mount", dataset); err != nil {
		return err
	}
	t.root, err = os.Lstat(t.path)
	return err
}

func removeManaged(ctx context.Context, path, dataset string) error {
	if dataset == "none" {
		dataset = ""
	}
	return (managedTree{path: path, dataset: dataset}).remove(ctx)
}

func (t managedTree) remove(ctx context.Context) error {
	real, err := filepath.EvalSymlinks(t.path)
	if err != nil || real != t.path || t.path == "/" {
		return fmt.Errorf("refusing to remove %q", t.path)
	}
	if t.root != nil {
		st, err := os.Lstat(t.path)
		if err != nil || !os.SameFile(st, t.root) {
			return errors.New("tree replaced during creation")
		}
	}
	if err := t.checkMounts(); err != nil {
		return err
	}
	if t.dataset != "" {
		if err := t.destroyDataset(ctx); err != nil {
			return err
		}
	}
	if t.dataset != "" || t.dir != nil && t.root == nil {
		// A failed ZFS create or a successful destroy can both leave a
		// bare mountpoint. Only remove the empty directory itself.
		st, err := os.Lstat(t.path)
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		if t.dir != nil && !os.SameFile(st, t.dir) {
			return errors.New("mountpoint replaced during creation")
		}
		return syscall.Rmdir(t.path)
	}
	if runtime.GOOS == "freebsd" {
		if err := runTool(ctx, "/bin/chflags", "-R", "-P", "-x", "0", t.path); err != nil {
			return err
		}
	}
	return os.RemoveAll(t.path)
}

func (t managedTree) destroyDataset(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "/sbin/zfs", "get", "-H", "-o", "value", "mountpoint", t.dataset).Output()
	if err != nil {
		return fmt.Errorf("checking dataset %s: %w", t.dataset, err)
	}
	if strings.TrimSuffix(string(out), "\n") != t.path {
		return errors.New("dataset mountpoint changed")
	}
	if t.dir != nil || t.shellJail {
		// Only discard snapshots of the leaf we just created. Recursive
		// destruction could also remove unrelated child datasets.
		out, err = exec.CommandContext(ctx, "/sbin/zfs", "list", "-H", "-d", "1", "-t", "snapshot", "-o", "name", t.dataset).Output()
		if err != nil {
			return fmt.Errorf("checking snapshots of %s: %w", t.dataset, err)
		}
		if len(out) > 0 {
			target := t.dataset + "@%"
			if t.shellJail {
				target = t.dataset + "@clean"
				if strings.TrimSpace(string(out)) != target {
					return fmt.Errorf("refusing to destroy additional snapshots of %s", t.dataset)
				}
			}
			if err = runTool(ctx, "/sbin/zfs", "destroy", target); err != nil {
				return err
			}
		}
	}
	return runTool(ctx, "/sbin/zfs", "destroy", t.dataset)
}

// Shell registrations have no managed path. Only adopt their default
// location with creation evidence. Custom paths require explicit ownership.
func ownedTree(c config.Settings, dir, mnt, method string) (string, bool) {
	fs := field(dir, "fs")
	if managed := field(dir, "managed"); managed != "" {
		return fs, managed == mnt
	}
	kind, name := filepath.Base(filepath.Dir(dir)), filepath.Base(dir)
	if !filepath.IsAbs(c.Base) || c.Base == "/" || mnt != filepath.Join(c.Base, kind, name) || method == "" || method == "null" || method == "none" {
		return "", false
	}
	created := field(dir, "created_fs")
	if created != "1" && !(kind == "jails" && created == "" && method != "-" && field(dir, "arch") != "" && field(dir, "version") != "" && field(dir, "timestamp") != "") {
		return "", false
	}
	expected := filepath.Join(c.Zpool, c.Zroot, kind, name)
	if fs != "" && fs != "none" && (c.Zpool == "" || fs != expected) {
		return "", false
	}
	// Shell ports registrations omit fs. Only infer it for an actual ZFS
	// mount whose dataset and mountpoint match the configuration.
	if kind == "ports" && fs == "" && c.Zpool != "" && !c.NoZFS {
		fs = expected
	}
	return fs, true
}
