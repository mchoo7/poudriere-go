package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"poudriere/internal/config"
	"poudriere/internal/freebsd"
)

// Match image.sh's exclusion list and src.conf precedence. The files are
// staged outside the image so a pre-script can inspect or extend them.
func imageInputs(work, exclude string, c config.Settings, o config.Options) error {
	merge := func(dst string, paths []string, defaults string) error {
		var text strings.Builder
		for _, path := range paths {
			buf, err := os.ReadFile(path)
			if os.IsNotExist(err) && dst == "src.conf" {
				continue
			}
			if err != nil {
				return err
			}
			text.Write(buf)
			if len(buf) > 0 && buf[len(buf)-1] != '\n' {
				text.WriteByte('\n')
			}
		}
		text.WriteString(defaults)
		return os.WriteFile(filepath.Join(work, dst), []byte(text.String()), 0600)
	}
	var paths []string
	if exclude != "" {
		paths = append(paths, exclude)
	}
	if err := merge("excludelist", paths, ".poudriere-snap-*\nusr/src\nvar/db/freebsd-update\nvar/db/etcupdate\nboot/kernel.old\nnxb-bin\n"); err != nil {
		return err
	}
	paths = nil
	for _, prefix := range []string{"", o.Jail + "-", "image-" + o.Jail + "-", "image-" + o.Jail + "-" + o.Set + "-"} {
		paths = append(paths, filepath.Join(c.Registry, prefix+"src.conf"))
	}
	return merge("src.conf", paths, "")
}

func imageAccounts(ctx context.Context, root, host string) error {
	etc := filepath.Join(root, "etc")
	if real, err := filepath.EvalSymlinks(etc); err != nil || real != etc {
		return errors.New("unsafe image etc directory")
	}
	if _, err := os.Lstat(etc + "/login.conf.orig"); err == nil {
		if err = os.Rename(etc+"/login.conf.orig", etc+"/login.conf"); err != nil {
			return err
		}
	}
	for _, file := range []string{"login.conf", "master.passwd", "rc.conf"} {
		path := filepath.Join(etc, file)
		info, err := os.Lstat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil || !info.Mode().IsRegular() {
			return fmt.Errorf("unexpected image file %s", path)
		}
		switch file {
		case "login.conf":
			err = runTool(ctx, "/usr/bin/cap_mkdb", path)
		case "master.passwd":
			err = runTool(ctx, "/usr/sbin/pwd_mkdb", "-d", etc, "-p", path)
		}
		if err != nil {
			return err
		}
	}
	if host == "" {
		return nil
	}
	if !validName(host) {
		return errors.New("invalid hostname in image script")
	}
	return runTool(ctx, "/usr/sbin/sysrc", "-q", "-f", etc+"/rc.conf", "hostname="+host)
}

var errImageUnmounted = errors.New("custom rawdisk is not mounted on WORLDDIR")
var imageUnit = regexp.MustCompile(`^md[0-9]+$`)

// Custom rawdisk scripts supply a vnode-backed md unit. Validate both the
// backing file and the mounted device before staging and again on teardown.
func verifyImageDisk(ctx context.Context, work, md string) error {
	if !imageUnit.MatchString(md) {
		return fmt.Errorf("invalid image memory disk %q", md)
	}
	out, err := exec.CommandContext(ctx, "/sbin/mdconfig", "-lv", "-u", md[2:]).Output()
	if err != nil {
		return err
	}
	fields := strings.Split(strings.TrimSpace(string(out)), "\t")
	raw := work + "/raw.img"
	st, e := os.Lstat(raw)
	if e != nil || !st.Mode().IsRegular() || len(fields) < 4 || fields[0] != md || fields[1] != "vnode" || fields[3] != raw {
		return errors.New("unexpected custom image backing file")
	}
	mounts, err := exec.CommandContext(ctx, "/sbin/mount", "-p").Output()
	if err != nil {
		return err
	}
	found := false
	for line := range strings.Lines(string(mounts)) {
		f := strings.Fields(line)
		if len(f) < 3 || !strings.HasPrefix(f[1], work+"/") {
			continue
		}
		if found || f[1] != work+"/world" || f[0] != "/dev/"+md || f[2] != "ufs" {
			return fmt.Errorf("unexpected image mount at %s", f[1])
		}
		found = true
	}
	if !found {
		return errImageUnmounted
	}
	return nil
}

func releaseImageDisk(work, md string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	if err := verifyImageDisk(ctx, work, md); errors.Is(err, errImageUnmounted) {
		return runTool(ctx, "/sbin/mdconfig", "-d", "-u", md[2:])
	} else if err != nil {
		return err
	}
	if err := runTool(ctx, "/sbin/umount", work+"/world"); err != nil {
		return err
	}
	return runTool(ctx, "/sbin/mdconfig", "-d", "-u", md[2:])
}

func finishRawDisk(root, name string) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	f, err := r.OpenFile("etc/fstab", os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0644)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(f, "/dev/ufs/%s / ufs rw 1 1\n", name)
	return errors.Join(err, f.Close())
}

// image.sh translates decimal media capacities before invoking either
// the pre-script or the disk tools. Round down, as truncate takes integers.
func mediaSize(value string, swap bool) (string, error) {
	if value == "" || value == "0" && swap {
		if swap {
			return "0", nil
		}
		return "", nil
	}
	idx := strings.IndexByte("mgt", strings.ToLower(value)[len(value)-1])
	if idx < 0 {
		return "", errors.New("image size needs a unit (m/g/t)")
	}
	digits := value[:len(value)-1]
	n, err := strconv.ParseFloat(digits, 64)
	if err != nil || !(n > 0) || strings.Trim(digits, "0123456789.") != "" {
		return "", fmt.Errorf("invalid image size %q", value)
	}
	mult := []float64{1, 1000, 1000000}[idx]
	suffix := "m"
	if swap {
		mult = 1000 / []float64{1.048576, 1.073741824, 1.099511627776}[idx]
		suffix = []string{"k", "m", "g"}[idx]
	} else {
		mult /= 1.024
	}
	if n*mult < 1 || n*mult >= 1<<63 {
		return "", fmt.Errorf("invalid image size %q", value)
	}
	return strconv.FormatInt(int64(n*mult), 10) + suffix, nil
}

func configureImage(ctx context.Context, c config.Settings, o config.Options, work, root string, v map[string]string) error {
	extra := v["EXTRADIR"]
	if extra != "" {
		path, err := filepath.Abs(extra)
		if err != nil {
			return err
		}
		if err = runTool(ctx, "/bin/cp", "-a", path+"/.", root); err != nil {
			return err
		}
		extra = path
	}
	if err := imageAccounts(ctx, root, v["HOSTNAME"]); err != nil {
		return err
	}
	if list := v["PACKAGELIST"]; list != "" {
		b := buildOptions{}
		if err := b.list(list); err != nil {
			return err
		}
		if len(b.Origins) == 0 {
			return errors.New("empty package list")
		}
		pool, err := freebsd.RegisteredPool(o, c, 1)
		if err != nil {
			return err
		}
		defer pool.Close()
		pool.ImageTemplate(root)
		source := work + "/installed"
		if err = pool.InstallImage(ctx, source, b.Origins); err != nil {
			return err
		}
		if err = os.RemoveAll(filepath.Join(source, "tmp/repos")); err != nil {
			return err
		}
		if err = freebsd.CopyContents(ctx, source, root, ""); err != nil {
			return err
		}
	}
	if extra != "" {
		if _, err := os.Stat(extra + ".mtree"); err == nil {
			return runTool(ctx, "/usr/sbin/mtree", "-U", "-f", extra+".mtree", "-p", root)
		}
	}
	return nil
}

func prepareRawDisk(ctx context.Context, work, name, size string) (string, error) {
	if size == "" {
		return "", errors.New("please specify the imagesize")
	}
	file := work + "/raw.img"
	if err := runTool(ctx, "/usr/bin/truncate", "-s", size, file); err != nil {
		return "", err
	}
	out, err := exec.CommandContext(ctx, "/sbin/mdconfig", "-a", "-t", "vnode", "-f", file).Output()
	if err != nil {
		return "", err
	}
	disk := strings.TrimSpace(string(out))
	if !imageUnit.MatchString(disk) {
		return "", errors.New("invalid mdconfig result")
	}
	if err := runTool(ctx, "/sbin/newfs", "-j", "-L", name, "/dev/"+disk); err != nil {
		return disk, err
	}
	return disk, runTool(ctx, "/sbin/mount", "/dev/"+disk, work+"/world")
}

func cleanupImageDisk(work string) error {
	if _, err := os.Lstat(work + "/raw.img"); os.IsNotExist(err) {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	data, err := exec.CommandContext(ctx, "/sbin/mdconfig", "-lv").Output()
	if err != nil {
		return err
	}
	for line := range strings.Lines(string(data)) {
		fields := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		if len(fields) < 4 || fields[1] != "vnode" || fields[3] != work+"/raw.img" || !imageUnit.MatchString(fields[0]) {
			continue
		}
		return releaseImageDisk(work, fields[0])
	}
	return nil
}
