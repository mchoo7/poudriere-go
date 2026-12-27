package freebsd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"syscall"
	"time"
)

// The lease lives one directory above the jail root. A worker acquires it
// after provisioning and holds it until teardown. A crashed supervisor
// releases the kernel lock even when it cannot run deferred cleanup.
type lease struct {
	Jail, Base, Dataset, Work string
	Master, MountLink         string `json:",omitempty"`
}

func (p *Pool) lease(work, name string) (*os.File, error) {
	f, err := os.OpenFile(filepath.Join(work, "owner.tmp"), os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err == nil {
		entry := lease{Jail: name, Base: p.layout.Base, Dataset: p.layout.Dataset, Work: work}
		entry.MountLink = p.layout.mountLink
		if p.Selectors.Jail != "" {
			entry.Master = p.Selectors.Master()
		}
		err = json.NewEncoder(f).Encode(entry)
	}
	if err == nil {
		err = f.Sync()
	}
	if err == nil {
		err = os.Rename(f.Name(), filepath.Join(work, "owner.json"))
	}
	if err != nil {
		f.Close()
		return nil, err
	}
	return f, nil
}

var workerID = regexp.MustCompile(`^pdgo_[0-9]+_[0-9]+$`)
var workID = regexp.MustCompile(`^pdgo-[0-9]+$`)
var memoryDisk = regexp.MustCompile(`^/dev/md[0-9]+$`)

// mdmfs chooses a free unit. Unmounting its UFS filesystem alone leaves
// that unit attached. Resolve it only at the verified worker mountpoint
// and never detach a device after a failed unmount.
func (p *Pool) unmountMFS(ctx context.Context, dst string) error {
	var table bytes.Buffer
	if err := p.cmd(ctx, &table, os.Stderr, "/sbin/mount", "-p"); err != nil {
		return err
	}
	unit := ""
	for line := range strings.Lines(table.String()) {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[1] != dst {
			continue
		}
		if unit != "" || fields[2] != "ufs" || !memoryDisk.MatchString(fields[0]) {
			return fmt.Errorf("unexpected memory disk mount at %s", dst)
		}
		unit = strings.TrimPrefix(fields[0], "/dev/md")
	}
	if unit == "" {
		return fmt.Errorf("missing memory disk mount at %s", dst)
	}
	if err := p.unmount(ctx, dst); err != nil {
		return err
	}
	if err := p.cmd(ctx, os.Stderr, os.Stderr, "/sbin/mdconfig", "-d", "-u", unit); err != nil {
		return fmt.Errorf("detaching md%s: %w", unit, err)
	}
	return nil
}

func (p *Pool) Recover(ctx context.Context) error {
	if p.layout == nil {
		return nil
	}
	entries, err := os.ReadDir(p.layout.Work)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.IsDir() || !workID.MatchString(entry.Name()) {
			continue
		}
		work := filepath.Join(p.layout.Work, entry.Name())
		if err := p.recoverOne(ctx, work); err != nil {
			return fmt.Errorf("recovering %s: %w", work, err)
		}
	}
	return nil
}

func (p *Pool) recoverOne(ctx context.Context, work string) error {
	f, err := os.OpenFile(filepath.Join(work, "owner.json"), os.O_RDWR|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer f.Close()
	err = syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
	if errors.Is(err, syscall.EWOULDBLOCK) {
		return nil
	}
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return errors.New("invalid lease")
	}
	pathInfo, err := os.Lstat(f.Name())
	if err != nil || !os.SameFile(info, pathInfo) {
		return nil
	}
	var owner lease
	if err = json.NewDecoder(io.LimitReader(f, 8192)).Decode(&owner); err != nil {
		return err
	}
	if owner.Base != p.layout.Base || owner.Dataset != p.layout.Dataset {
		return nil
	}
	if owner.Master != "" && owner.Master != p.Selectors.Master() {
		return nil
	}
	resident := owner.Master != "" && strings.HasPrefix(owner.Jail, owner.Master+"-") && masterWorker.MatchString(strings.TrimPrefix(owner.Jail, owner.Master+"-"))
	reference := owner.Master != "" && owner.Jail == owner.Master && validMasterName(owner.Master) && filepath.Base(owner.MountLink) == "ref"
	if owner.Work != work || !(p.layout.Manual == "" && (workerID.MatchString(owner.Jail) || resident || reference) || p.layout.Manual != "" && owner.Jail == p.layout.Manual) || strings.ContainsAny(work, " \t\n\\") {
		return errors.New("unsafe lease")
	}
	root := filepath.Join(work, "root")
	if real, e := realDir(root); e != nil || real != root {
		return errors.New("unexpected jail root")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var out bytes.Buffer
	exec := func(bin string, args ...string) error {
		out.Reset()
		return p.cmd(ctx, &out, os.Stderr, bin, args...)
	}
	if err = exec(jls, "-d", "name", "path"); err != nil {
		return err
	}
	running := false
	for line := range strings.Lines(out.String()) {
		name, path, _ := strings.Cut(strings.TrimSpace(line), " ")
		if name == owner.Jail || path == root {
			if name != owner.Jail || path != root {
				return errors.New("jail identity mismatch")
			}
			running = true
		}
	}
	if running {
		if err := exec(jail, "-r", owner.Jail); err != nil {
			return err
		}
	}
	// Use the mount table to allow an already partially completed teardown.
	// Never traverse a directory containing a mount we did not provision.
	if err = exec("/sbin/mount", "-p"); err != nil {
		return err
	}
	var mounts []string
	var diskWork, mdWork string
	snap, clone := owner.Dataset+"@"+filepath.Base(work), owner.Dataset+"-"+filepath.Base(work)
	for line := range strings.Lines(out.String()) {
		v := strings.Fields(line)
		if len(v) < 3 || v[1] != work && !strings.HasPrefix(v[1], work+"/") {
			continue
		}
		dst := v[1]
		switch {
		case (dst == root || dst == work+"/packages") && v[2] == "tmpfs":
		case dst == root+"/wrkdirs" && v[2] == "ufs" && memoryDisk.MatchString(v[0]):
			mdWork = dst
		case dst == root+"/wrkdirs" && v[2] == "nullfs" && p.layout.Settings.TmpfsScratch != "" && v[0] == filepath.Join(p.layout.Settings.TmpfsScratch, filepath.Base(work)):
			diskWork = v[0]
		case dst == root && owner.Dataset != "" && v[0] == clone && v[2] == "zfs":
			continue
		case strings.HasPrefix(dst, root+"/overlays/") && treeName.MatchString(strings.TrimPrefix(dst, root+"/overlays/")) && v[2] == "nullfs":
		case knownDevice(v[2], strings.TrimPrefix(dst, root)):
		case v[2] == "nullfs" && p.layout.baseMount(v[0], dst, root):
		case (dst == root+"/wrkdirs" || dst == root+"/usr/local" || dst == root+"/.p" || dst == root+"/var/db/ports") && v[2] == "tmpfs":
		case p.layout.Settings.CacheDir != "" && v[0] == p.layout.Settings.CacheDir && dst == root+cachePath(p.layout.Settings) && v[2] == "nullfs":
		case slices.Contains([]string{root + "/usr/ports", root + "/distfiles", root + "/packages", root + "/var/db/ports"}, dst) && v[2] == "nullfs":
		default:
			return fmt.Errorf("unknown mount %s", dst)
		}
		if real, e := realDir(dst); e != nil || real != dst {
			return errors.New("mount path changed")
		}
		mounts = append(mounts, dst)
	}
	for _, m := range slices.Backward(mounts) {
		err = p.releaseMount(ctx, m, m == mdWork)
		if err != nil {
			return err
		}
	}
	if diskWork != "" {
		if err = clearWork(ctx, p, diskWork); err != nil {
			return err
		}
	}
	if owner.Dataset != "" {
		pool, _, _ := strings.Cut(owner.Dataset, "/")
		if err = exec("/sbin/zfs", "list", "-H", "-t", "all", "-o", "name,mountpoint,origin", "-r", pool); err != nil {
			return err
		}
		var haveClone, haveSnapshot, haveBaseline bool
		for line := range strings.Lines(out.String()) {
			cols := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
			switch cols[0] {
			case clone:
				if len(cols) != 3 || cols[1] != root || cols[2] != snap {
					return errors.New("clone identity mismatch")
				}
				haveClone = true
			case snap:
				haveSnapshot = true
			case clone + "@prepkg":
				haveBaseline = true
			}
		}
		if haveClone {
			if haveBaseline && resident {
				if err = exec("/sbin/zfs", "destroy", clone+"@prepkg"); err != nil {
					return err
				}
			}
			if err = exec("/sbin/zfs", "destroy", clone); err != nil {
				return err
			}
		}
		if haveSnapshot {
			if err = exec("/sbin/zfs", "destroy", snap); err != nil {
				return err
			}
		}
	}
	if err = exec("/sbin/mount", "-p"); err != nil {
		return err
	}
	for line := range strings.Lines(out.String()) {
		v := strings.Fields(line)
		if len(v) >= 2 && (v[1] == work || strings.HasPrefix(v[1], work+"/")) {
			return fmt.Errorf("mount remains at %s", v[1])
		}
	}
	// A reference hook can produce a private copy even with a ZFS
	// registration. At this point all mounts have been checked and removed.
	if _, e := os.Lstat(root); e == nil {
		if err = exec("/bin/chflags", "-R", "-P", "0", work); err != nil {
			return err
		}
	}
	if err = removeMountLink(p.layout.Settings.Data, owner.MountLink, root); err != nil {
		return err
	}
	return os.RemoveAll(work)
}

func clearWork(ctx context.Context, p *Pool, path string) error {
	if real, e := realDir(path); e != nil || real != path {
		return errors.New("unexpected scratch directory")
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
	defer cancel()
	if err := p.cmd(cleanup, os.Stderr, os.Stderr, "/bin/chflags", "-R", "-P", "0", path); err != nil {
		return err
	}
	return os.RemoveAll(path)
}

// After jail -r, network connections can keep a dying jail's root
// referenced for over a minute. Retry EBUSY only, never force a detach
// or follow a replaced mount point.
func (p *Pool) unmount(ctx context.Context, path string) error {
	var diagnostic bytes.Buffer
	var original os.FileInfo
	deadline := time.Now().Add(90 * time.Second)
	for attempt := 0; ; attempt++ {
		actual, err := realDir(path)
		if err != nil || actual != path {
			return fmt.Errorf("unexpected mount path %s", path)
		}
		st, err := os.Stat(path)
		if err != nil {
			return err
		}
		if original != nil && !os.SameFile(original, st) {
			return fmt.Errorf("mount changed at %s", path)
		}
		original = st
		diagnostic.Reset()
		err = p.cmd(ctx, os.Stderr, &diagnostic, "/sbin/umount", path)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) || (!errors.Is(err, syscall.EBUSY) && !strings.Contains(diagnostic.String(), "Device busy")) {
			return fmt.Errorf("unmount %s: %w: %s", path, err, strings.TrimSpace(diagnostic.String()))
		}
		select {
		case <-time.After(50 * time.Millisecond << min(attempt, 6)):
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

func (p *Pool) releaseMount(ctx context.Context, path string, md bool) error {
	if real, err := filepath.EvalSymlinks(path); err != nil || real != path {
		return errors.New("mount path changed")
	}
	if md {
		return p.unmountMFS(ctx, path)
	}
	return p.unmount(ctx, path)
}
