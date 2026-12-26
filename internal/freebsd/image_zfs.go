package freebsd

import (
	"cmp"
	"compress/gzip"
	"context"
	"crypto/sha512"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
)

const zfsTool = "/sbin/zfs"

func receiveImage(ctx context.Context, source string, compressed bool, args ...string) error {
	f, e := os.Open(source)
	if e != nil {
		return e
	}
	defer f.Close()
	c := exec.CommandContext(ctx, zfsTool, append([]string{"receive"}, args...)...)
	c.Stdin = f
	if compressed {
		r, e := gzip.NewReader(f)
		if e != nil {
			return e
		}
		defer r.Close()
		c.Stdin = r
	}
	c.Stderr = os.Stderr
	return c.Run()
}

func streamImage(ctx context.Context, path string, compressed bool, args ...string) (string, error) {
	f, e := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0644)
	if e != nil {
		return "", e
	}
	c := exec.CommandContext(ctx, zfsTool, args...)
	c.Stdout, c.Stderr = f, os.Stderr
	if !compressed {
		return "", errors.Join(c.Run(), f.Close())
	}
	digest := sha512.New()
	z, _ := gzip.NewWriterLevel(f, gzip.BestSpeed)
	c.Stdout = io.MultiWriter(digest, z)
	e = errors.Join(c.Run(), z.Close(), f.Close())
	return fmt.Sprintf("%x", digest.Sum(nil)), e
}

func (b Image) snapshot(ctx context.Context) (files []string, err error) {
	if !treeName.MatchString(b.Snapshot) || !treeName.MatchString(b.Zpool) {
		return nil, errors.New("zsnapshot requires ZPOOL and a snapshot name (-S)")
	}
	mount := b.Work + "/mnt"
	dataset := b.Zpool + "/pd" + filepath.Base(b.Work)
	previous := dataset + "@previous"
	current := dataset + "@" + b.Snapshot
	var version string
	if b.Origin != "" {
		err = receiveImage(ctx, b.Origin, true, "-u", "-o", "mountpoint="+mount, previous)
	} else {
		err = imageTool(ctx, zfsTool, "create", "-o", "compression=lz4", "-o", "mountpoint="+mount, dataset)
	}
	if err != nil {
		return nil, err
	}
	defer func() { err = errors.Join(err, imageTool(context.Background(), zfsTool, "destroy", "-r", dataset)) }()
	if b.Origin != "" {
		if err = imageTool(ctx, zfsTool, "mount", dataset); err != nil {
			return nil, err
		}
		r, e := os.OpenRoot(mount)
		if e != nil {
			return nil, e
		}
		data, e := r.ReadFile(".version")
		r.Close()
		if e != nil {
			return nil, e
		}
		version = strings.TrimSpace(string(data))
		// The received snapshot retains the old files. Only clear the working
		// dataset, after checking exactly which filesystem is mounted here.
		currentMount, e := exec.CommandContext(ctx, zfsTool, "get", "-Ho", "value", "mountpoint", dataset).Output()
		if e != nil || strings.TrimSpace(string(currentMount)) != mount {
			return nil, errors.New("unexpected snapshot mountpoint")
		}
		if e = imageTool(ctx, "/bin/chflags", "-R", "-P", "0", mount); e != nil {
			return nil, e
		}
		entries, e := os.ReadDir(mount)
		if e != nil {
			return nil, e
		}
		for _, entry := range entries {
			if entry.Name() == ".zfs" {
				continue
			}
			if e = os.RemoveAll(mount + "/" + entry.Name()); e != nil {
				return nil, e
			}
		}
	}
	if err = CopyContents(ctx, b.Root, mount, ""); err != nil {
		return nil, err
	}
	if err = os.Remove(mount + "/.version"); err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	if err = os.WriteFile(mount+"/.version", []byte(b.Snapshot+"\n"), 0644); err != nil {
		return nil, err
	}
	base := b.Work + "/" + b.Name + "-" + b.Snapshot
	changed := base + ".modified.files"
	if b.Origin != "" {
		if _, err = streamImage(ctx, changed, false, "diff", previous, dataset); err != nil {
			return nil, err
		}
		files = append(files, changed)
	}
	for _, op := range [][]string{{"unmount", dataset}, {"set", "mountpoint=none", dataset}, {"snapshot", current}} {
		if err = imageTool(ctx, zfsTool, op...); err != nil {
			return nil, err
		}
	}
	manifest := map[string]any{"name": b.Name, "version": b.Snapshot}
	for _, kind := range []string{"full", "incr"} {
		args := []string{"send"}
		if kind == "incr" {
			if b.Origin == "" {
				continue
			}
			args = append(args, "-i", previous)
		}
		path := base + "." + kind + ".img.gz"
		digest, e := streamImage(ctx, path, true, append(args, current)...)
		if e != nil {
			return nil, e
		}
		props := map[string]string{"sha512": digest, "filename": filepath.Base(path)}
		if kind == "incr" {
			props["previous"] = version
			props["changed"] = filepath.Base(changed)
		}
		manifest[kind] = props
		files = append(files, path)
	}
	data, err := json.Marshal(manifest)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{base + ".manifest.json", b.Work + "/" + b.Name + "-latest.manifest.json"} {
		if err = os.WriteFile(name, append(data, '\n'), 0644); err != nil {
			return nil, err
		}
		files = append(files, name)
	}
	return files, nil
}

// A temporary import name and an alternate root keep the image independent
// of the host pool, even when the host boots from a pool named zroot.
func (b Image) zfs(ctx context.Context, raw string, size int64, mode string) (files []string, err error) {
	for _, v := range []string{b.PoolName, b.BERoot, b.BootFS, b.Snapshot} {
		if !treeName.MatchString(v) {
			return nil, fmt.Errorf("invalid ZFS name %q", v)
		}
	}
	f, err := os.OpenFile(raw, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err = errors.Join(f.Truncate(size), f.Close()); err != nil {
		return nil, err
	}
	attach := exec.CommandContext(context.WithoutCancel(ctx), "/sbin/mdconfig", "-a", "-t", "vnode", "-f", raw)
	attach.Stderr = os.Stderr
	out, err := attach.Output()
	if err != nil {
		return nil, err
	}
	device := strings.TrimSpace(string(out))
	if !regexp.MustCompile("^md[0-9]+$").MatchString(device) {
		return nil, fmt.Errorf("unexpected md device %q", device)
	}
	mounted := false
	defer func() {
		if !mounted {
			err = errors.Join(err, imageTool(context.Background(), "/sbin/mdconfig", "-d", "-u", device[2:]))
		}
	}()
	pool := "pd" + filepath.Base(b.Work)
	mount := b.Work + "/mnt"
	opts := []string{"create", "-O", "mountpoint=/" + b.PoolName, "-O", "canmount=noauto", "-O", "compression=on", "-O", "atime=off", "-t", pool, "-R", mount}
	if b.Compatibility != "" {
		opts = append(opts, "-o", "compatibility="+b.Compatibility)
	}
	if err = imageTool(context.WithoutCancel(ctx), "/sbin/zpool", append(opts, b.PoolName, "/dev/"+device)...); err != nil {
		return nil, err
	}
	mounted = true
	defer func() {
		e := imageTool(context.Background(), "/sbin/zpool", "export", pool)
		if e == nil {
			mounted = false
		}
		err = errors.Join(err, e)
	}()
	be := pool + "/" + b.BERoot + "/" + b.BootFS
	if b.Origin != "" {
		if err = receiveImage(ctx, b.Origin, false, "-F", pool); err != nil {
			return nil, err
		}
		isMounted, e := exec.CommandContext(ctx, zfsTool, "get", "-Ho", "value", "mounted", be).Output()
		if e != nil {
			return nil, e
		}
		if strings.TrimSpace(string(isMounted)) == "no" {
			if err = imageTool(ctx, zfsTool, "mount", be); err != nil {
				return nil, err
			}
		}
	} else {
		for _, d := range []struct{ name, properties string }{
			{b.BERoot, "mountpoint=none"}, {b.BERoot + "/" + b.BootFS, "mountpoint=/"}, {"tmp", "mountpoint=/tmp setuid=off"},
			{"usr", "mountpoint=/usr canmount=off"}, {"usr/home", ""}, {"usr/ports", "setuid=off"}, {"usr/src", ""}, {"usr/obj", ""},
			{"var", "mountpoint=/var canmount=off"}, {"var/audit", "exec=off setuid=off"}, {"var/crash", "exec=off setuid=off"},
			{"var/log", "exec=off setuid=off"}, {"var/mail", "atime=on"}, {"var/tmp", "setuid=off"},
		} {
			args := []string{"create"}
			for _, p := range strings.Fields(d.properties) {
				args = append(args, "-o", p)
			}
			if err = imageTool(ctx, zfsTool, append(args, pool+"/"+d.name)...); err != nil {
				return nil, err
			}
		}
	}
	if err = CopyContents(ctx, b.Root, mount, ""); err != nil {
		return nil, err
	}
	for _, op := range [][]string{{"/sbin/zpool", "set", "bootfs=" + be, pool}, {"/sbin/zpool", "set", "autoexpand=on", pool}, {zfsTool, "set", "canmount=noauto", be}, {zfsTool, "snapshot", "-r", pool + "@" + b.Snapshot}} {
		if err = imageTool(ctx, op[0], op[1:]...); err != nil {
			return nil, err
		}
	}
	if strings.HasPrefix(mode, "send") {
		for _, kind := range []string{"full", "be"} {
			if !strings.Contains(mode, kind) && !(mode == "send" && kind == "full") {
				continue
			}
			dataset := pool
			if kind == "be" {
				dataset = be
			}
			args := append([]string{"send"}, strings.Fields(cmp.Or(b.Replication, "-Rec"))...)
			path := b.Work + "/" + b.Name + "." + kind + ".zfs"
			if _, err = streamImage(ctx, path, false, append(args, dataset+"@"+b.Snapshot)...); err != nil {
				return nil, err
			}
			files = append(files, path)
		}
	}
	return files, nil
}
