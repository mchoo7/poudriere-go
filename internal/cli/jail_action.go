package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"syscall"

	"poudriere/internal/freebsd"
)

func (a treeCommand) jailAction(ctx context.Context) (int, error) {
	switch a.action {
	case 'c':
		return a.createJail(ctx)
	case 'i':
		return a.withTree(ctx, func(context.Context, string, string) (int, error) {
			return result(jailInfo(a.settings, a.options, a.dir, a.flags.has('p')))
		})
	case 's', 'k':
		return a.manualJail(ctx)
	case 'd':
		// An absent registry entry does not imply that a builder has stopped.
		// Guard every delete, including the orphan cleanup path below.
		release, e := guardJailDeletion(ctx, a.settings.Data, a.name)
		if e != nil {
			return 1, e
		}
		defer release()
		return a.withTree(ctx, a.deleteTree)
	case 'r':
		return a.withTree(ctx, a.renameJail)
	case 'u':
		return a.withTree(ctx, a.updateJail)
	}
	return usageError("jail", nil)
}

func (a treeCommand) cleanOrphan(ctx context.Context) (int, error) {
	c, name, f := a.settings, a.name, a.flags
	terminal(c.Colors).notice("[00:00:00]", c.Colors.Warn, "Warning", "Jail does not exist. Proceeding with cleanup.", false)
	if len(f['C']) > 0 {
		if !f.has('y') && !confirmDelete("Delete jail "+name+"?") {
			return 1, fmt.Errorf("deletion of %s %s cancelled", a.kind, name)
		}
	}
	if e := cleanJail(ctx, c, name, f['C']); e != nil {
		return 1, e
	}
	fmt.Printf("[00:00:00] Removing %s jail... done\n", name)
	return 0, nil
}

func (a treeCommand) renameJail(ctx context.Context, _, _ string) (int, error) {
	f, dir, base, c, name := a.flags, a.dir, a.base, a.settings, a.name
	if !validName(f.get('r')) {
		return 64, errors.New("invalid new name")
	}
	if err := os.Rename(dir, filepath.Join(base, f.get('r'))); err != nil {
		return 1, err
	}
	terminal(c.Colors).notice("[00:00:00]", c.Colors.Warn, "Warning", "The packages, logs and filesystems have not been renamed.", false)
	return result(cleanJailData(ctx, c, name, []string{"cache"}, false))
}

func (a treeCommand) manualJail(ctx context.Context) (int, error) {
	c, o, action, op := a.settings, a.options, a.action, a.op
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
	return a.withTree(ctx, func(ctx context.Context, _, _ string) (int, error) {
		b := buildOptions{Options: o}
		return result(freebsd.ManualJail(ctx, c, o, action == 's', b.jailHooks(ctx, c)))
	})
}
