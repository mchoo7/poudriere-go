package freebsd

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Image writes into a private staging directory. The caller publishes only
// the returned files once all temporary filesystems have been detached.
type Image struct {
	Work, Root, Name, Arch, Kind                 string
	Size, Swap, Miniroot                         string
	SwapFirst                                    bool
	Compatibility, Origin, Replication, Snapshot string
	PoolName, BERoot, BootFS, Zpool              string
}

func imageTool(ctx context.Context, cmd string, args ...string) error {
	c := exec.CommandContext(ctx, cmd, args...)
	c.Stdout, c.Stderr = os.Stdout, os.Stderr
	if err := c.Run(); err != nil {
		return fmt.Errorf("%s %v: %w", cmd, args, err)
	}
	return nil
}

func imageSize(raw string) (int64, error) {
	if raw == "" {
		return 0, nil
	}
	lower := strings.ToLower(raw)
	if strings.HasSuffix(lower, "b") {
		lower = strings.TrimSuffix(lower, "b")
	}
	var shift int
	if n := len(lower); n > 0 {
		if unit := strings.IndexByte("kmgtp", lower[n-1]); unit >= 0 {
			shift = (unit + 1) * 10
			lower = lower[:n-1]
		}
	}
	n, err := strconv.ParseUint(lower, 10, 63-shift)
	if err != nil {
		return 0, fmt.Errorf("invalid image size %q", raw)
	}
	return int64(n) << shift, nil
}

func appendImage(root, file, content string) error {
	r, e := os.OpenRoot(root)
	if e != nil {
		return e
	}
	defer r.Close()
	f, e := r.OpenFile(file, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0644)
	if e != nil {
		return e
	}
	_, e = io.WriteString(f, "\n"+content+"\n")
	return errors.Join(e, f.Close())
}

func (b Image) filesystem(ctx context.Context, src, out, label string, size int64) error {
	args := []string{"-t", "ffs", "-o", "version=2,label=" + label}
	if size > 0 {
		// Subtracting a decimal swap capacity can leave a partition
		// between FFS blocks. Keep the filesystem inside the partition.
		size -= size % (32 << 10)
		if size == 0 {
			return errors.New("image is smaller than one FFS block")
		}
		args = append(args, "-s", strconv.FormatInt(size, 10))
	}
	return imageTool(ctx, "/usr/sbin/makefs", append(args, out, src)...)
}

func (b Image) efi(ctx context.Context) (string, error) {
	source := "loader.efi"
	if b.Kind == "firmware" {
		source = "gptboot.efi"
	}
	out := b.Work + "/.efi.img"
	return out, b.MakeESP(ctx, out, 10, b.Root+"/boot/"+source)
}

// MakeESP is shared by the built-in media generators and make_esp_file
// in user-provided image scripts.
func (b Image) MakeESP(ctx context.Context, out string, size int, source string) error {
	arch, cpu := Arch(b.Arch)
	loader := map[string]string{"i386": "ia32", "amd64": "x64", "aarch64": "aa64", "armv7": "arm", "armv6": "arm", "riscv64": "riscv64"}[cpu]
	if loader == "" {
		return fmt.Errorf("no EFI loader for %s", arch)
	}
	tree, err := os.MkdirTemp(b.Work, ".esp-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tree)
	if err := os.MkdirAll(tree+"/EFI/BOOT", 0755); err != nil {
		return err
	}
	if err := imageTool(ctx, "/bin/cp", source, tree+"/EFI/BOOT/boot"+loader+".efi"); err != nil {
		return err
	}
	bits := 16
	if size >= 33 {
		bits = 32
	} else if size < 2 {
		bits = 12
	}
	options := fmt.Sprintf("fat_type=%d,sectors_per_cluster=1,volume_label=EFISYS", bits)
	if err := imageTool(ctx, "/usr/sbin/makefs", "-t", "msdos", "-o", options, "-s", strconv.Itoa(size)+"m", out, tree); err != nil {
		return err
	}
	// makefs can return success for a zero-filled image.
	return imageTool(ctx, "/sbin/fsck_msdosfs", "-n", out)
}

func (b Image) gpt(ctx context.Context, fs, out string, zfs bool) error {
	esp, err := b.efi(ctx)
	if err != nil {
		return err
	}
	args := []string{"-s", "gpt", "-p", "efi/efiboot0:=" + esp}
	if b.Arch == "amd64" || b.Arch == "i386" {
		boot := "gptboot"
		if zfs {
			boot = "gptzfsboot"
		}
		args = append(args, "-b", b.Root+"/boot/pmbr", "-p", "freebsd-boot:="+b.Root+"/boot/"+boot)
	}
	swap := func() {
		if b.Swap != "" && b.Swap != "0" {
			args = append(args, "-p", "freebsd-swap/swapspace::"+b.Swap)
		}
	}
	if b.SwapFirst {
		swap()
	}
	switch {
	case zfs:
		args = append(args, "-p", "freebsd-zfs:="+fs)
	case b.Kind == "firmware":
		for _, part := range []string{b.Name + "1", b.Name + "2"} {
			args = append(args, "-p", "freebsd-ufs/"+part+":="+fs)
		}
		for _, label := range []string{"cfg", "data"} {
			img := b.Work + "/." + label + ".img"
			if err = b.filesystem(ctx, b.Root+"/"+label, img, label, 32<<20); err != nil {
				return err
			}
			args = append(args, "-p", "freebsd-ufs/"+label+":="+img)
		}
	default:
		args = append(args, "-p", "freebsd-ufs/"+b.Name+":="+fs)
	}
	if !b.SwapFirst {
		swap()
	}
	if !zfs && b.Size != "" {
		args = append(args, "--capacity", b.Size)
	}
	return imageTool(ctx, "/usr/bin/mkimg", append(args, "-o", out)...)
}

func (b Image) iso(ctx context.Context, tree, out string) error {
	esp, err := b.efi(ctx)
	if err != nil {
		return err
	}
	args := []string{"-t", "cd9660", "-o", "rockridge", "-o", "label=" + strings.ToUpper(b.Name), "-o", "publisher=poudriere"}
	if b.Arch == "amd64" || b.Arch == "i386" {
		args = append(args, "-o", "bootimage=i386;"+tree+"/boot/cdboot")
	}
	args = append(args, "-o", "bootimage=i386;"+esp, "-o", "platformid=efi", "-o", "no-emul-boot", out, tree)
	if err = imageTool(ctx, "/usr/sbin/makefs", args...); err != nil || b.Kind != "hybridiso" {
		return err
	}
	data, err := exec.CommandContext(ctx, "/usr/bin/etdump", "--format", "shell", out).Output()
	if err != nil {
		return err
	}
	var espPart string
	for line := range strings.Lines(string(data)) {
		values := map[string]string{}
		for _, kv := range strings.Fields(strings.ReplaceAll(line, ";", " ")) {
			k, v, _ := strings.Cut(kv, "=")
			values[k] = strings.Trim(v, "'\"")
		}
		if values["et_platform"] != "efi" {
			continue
		}
		lba, _ := strconv.ParseUint(values["et_lba"], 10, 32)
		sectors, _ := strconv.ParseUint(values["et_sectors"], 10, 32)
		if lba > 0 && sectors > 0 {
			espPart = fmt.Sprintf("efi/efiboot0::%d:%d", sectors*512, lba*2048)
		}
	}
	if espPart == "" {
		return errors.New("missing EFI partition in ISO")
	}
	st, err := os.Stat(out)
	if err != nil {
		return err
	}
	header := b.Work + "/hybrid.img"
	if err = imageTool(ctx, "/usr/bin/mkimg", "-s", "gpt", "--capacity", strconv.FormatInt(st.Size(), 10), "-b", tree+"/boot/pmbr", "-p", "freebsd-boot:="+tree+"/boot/isoboot", "-p", espPart, "-o", header); err != nil {
		return err
	}
	return imageTool(ctx, "/bin/dd", "if="+header, "of="+out, "bs=32k", "count=1", "conv=notrunc")
}

func (b Image) firmware(ctx context.Context) error {
	for _, dir := range []string{"cfg", "data", "conf/base", "conf/default/var", "conf/default/etc"} {
		if err := os.MkdirAll(b.Root+"/"+dir, 0755); err != nil {
			return err
		}
	}
	for name, content := range map[string]string{
		"etc/fstab":    "/dev/gpt/" + b.Name + "1 / ufs ro 1 1\n/dev/gpt/cfg /cfg ufs rw,noatime,noauto 2 2\n/dev/gpt/data /data ufs rw,noatime,noauto,failok 2 2",
		"etc/diskless": "", "etc/nanobsd.conf": "NANO_DRIVE=gpt/" + b.Name,
	} {
		if err := appendImage(b.Root, name, content); err != nil {
			return err
		}
	}
	if st, e := os.Lstat(b.Root + "/usr/local/etc"); e == nil && st.IsDir() {
		if err := os.Rename(b.Root+"/usr/local/etc", b.Root+"/etc/local"); err != nil {
			return err
		}
		if err := os.Symlink("/etc/local", b.Root+"/usr/local/etc"); err != nil {
			return err
		}
	}
	for _, dir := range []string{"etc", "var"} {
		if err := CopyTree(ctx, b.Root+"/"+dir, b.Root+"/conf/base/"+dir); err != nil {
			return err
		}
		if err := os.WriteFile(b.Root+"/conf/base/"+dir+"/md_size", []byte("32m\n"), 0644); err != nil {
			return err
		}
	}
	if err := os.RemoveAll(b.Root + "/tmp"); err != nil {
		return err
	}
	return os.Symlink("/var/tmp", b.Root+"/tmp")
}

func (b Image) miniroot(ctx context.Context, out string) error {
	dir := b.Work + "/miniroot"
	for _, d := range strings.Fields("etc dev boot bin usr/bin libexec lib usr/lib sbin") {
		if err := os.MkdirAll(dir+"/"+d, 0755); err != nil {
			return err
		}
	}
	files := strings.Fields("bin/kenv bin/ls bin/mkdir bin/sh bin/sleep etc/pwd.db etc/spwd.db libexec/ld-elf.so.1 sbin/fasthalt sbin/fastboot sbin/halt sbin/ifconfig sbin/init sbin/mdconfig sbin/mount sbin/newfs sbin/ping sbin/reboot sbin/route sbin/umount usr/bin/bsdtar usr/bin/fetch usr/bin/sed")
	for _, lib := range []string{"lib", "usr/lib"} {
		matches, err := filepath.Glob(b.Root + "/" + lib + "/*.so.*")
		if err != nil {
			return err
		}
		for _, m := range matches {
			files = append(files, strings.TrimPrefix(m, b.Root+"/"))
		}
	}
	if err := imageTool(ctx, "/usr/bin/tar", append([]string{"-cf", b.Work + "/mini.tar", "-C", b.Root}, files...)...); err != nil {
		return err
	}
	if err := imageTool(ctx, "/usr/bin/tar", "-xpf", b.Work+"/mini.tar", "-C", dir); err != nil {
		return err
	}
	if err := imageTool(ctx, "/bin/cp", "-a", b.Miniroot+"/.", dir); err != nil {
		return err
	}
	if err := b.filesystem(ctx, dir, out, "miniroot", 0); err != nil {
		return err
	}
	return imageTool(ctx, "/usr/bin/gzip", "-9", out)
}

func (b Image) Generate(ctx context.Context) ([]string, error) {
	size, err := imageSize(b.Size)
	if err != nil {
		return nil, err
	}
	swap, err := imageSize(b.Swap)
	if err != nil {
		return nil, err
	}
	base := b.Work + "/" + b.Name
	raw := b.Work + "/.raw.img"
	media, mode, _ := strings.Cut(b.Kind, "+")
	if media == "tar" {
		result := []string{base + ".txz"}
		if b.Miniroot != "" {
			if err = b.miniroot(ctx, base+"-miniroot"); err != nil {
				return nil, err
			}
			result = append(result, base+"-miniroot.gz")
		}
		return result, imageTool(ctx, "/usr/bin/tar", "-cJf", result[0], "-C", b.Root, ".")
	}
	if media == "zsnapshot" {
		return b.snapshot(ctx)
	}
	if _, err = os.Stat(b.Root + "/boot/kernel/kernel"); err != nil {
		return nil, fmt.Errorf("the %s media type requires a jail with a kernel", b.Kind)
	}
	if size == 0 && media != "iso" && media != "hybridiso" {
		return nil, errors.New("please specify the imagesize")
	}
	if swap > 0 {
		if err = appendImage(b.Root, "etc/fstab", "/dev/gpt/swapspace none swap sw 0 0"); err != nil {
			return nil, err
		}
	}
	if media == "zfs" || media == "zrawdisk" {
		b.PoolName = cmp.Or(b.PoolName, "zroot")
		b.BERoot = cmp.Or(b.BERoot, "ROOT")
		b.BootFS = cmp.Or(b.BootFS, "default")
		b.Snapshot = cmp.Or(b.Snapshot, b.Name)
		if media == "zrawdisk" {
			b.PoolName = b.Name + "root"
			mode = "raw"
		}
		if err = appendImage(b.Root, "boot/loader.conf", "zfs_load=\"YES\""); err != nil {
			return nil, err
		}
		files, err := b.zfs(ctx, raw, size, mode)
		if err != nil || len(files) > 0 {
			return files, err
		}
		if mode == "raw" {
			return []string{base + ".img"}, os.Rename(raw, base+".img")
		}
		return []string{base + ".img"}, b.gpt(ctx, raw, base+".img", true)
	}
	tree := b.Root
	if mode == "mfs" || mode == "zmfs" {
		tree = b.Work + "/out"
		if err = os.MkdirAll(tree, 0755); err != nil {
			return nil, err
		}
		if err = appendImage(b.Root, "etc/fstab", "/dev/ufs/"+b.Name+" / ufs rw 0 0"); err != nil {
			return nil, err
		}
		if err = b.filesystem(ctx, b.Root, tree+"/mfsroot", b.Name, 0); err != nil {
			return nil, err
		}
		if mode == "zmfs" {
			if err = imageTool(ctx, "/usr/bin/gzip", "-9", tree+"/mfsroot"); err != nil {
				return nil, err
			}
		}
		if err = CopyTree(ctx, b.Root+"/boot", tree+"/boot"); err != nil {
			return nil, err
		}
		if err = appendImage(tree, "boot/loader.conf", "tmpfs_load=\"YES\"\nmfs_load=\"YES\"\nmfs_type=\"mfs_root\"\nmfs_name=\"/mfsroot\"\nvfs.root.mountfrom=\"ufs:/dev/ufs/"+b.Name+"\""); err != nil {
			return nil, err
		}
	} else if media == "iso" || media == "hybridiso" {
		if err = appendImage(tree, "etc/fstab", "/dev/iso9660/"+strings.ToUpper(b.Name)+" / cd9660 ro 0 0\ntmpfs /tmp tmpfs rw,mode=1777 0 0"); err != nil {
			return nil, err
		}
	} else if media == "firmware" || media == "rawfirmware" {
		if err = b.firmware(ctx); err != nil {
			return nil, err
		}
		size = (size - swap - (76 << 20)) / 2
	} else if err = appendImage(tree, "etc/fstab", "/dev/ufs/"+b.Name+" / ufs rw 1 1"); err != nil {
		return nil, err
	}
	if media == "iso" || media == "hybridiso" {
		return []string{base + ".iso"}, b.iso(ctx, tree, base+".iso")
	}
	if media == "usb" {
		size -= swap + 12<<20
	}
	if size <= 0 {
		return nil, errors.New("image size too small for requested partitions")
	}
	if err = b.filesystem(ctx, tree, raw, b.Name, size); err != nil {
		return nil, err
	}
	switch media {
	case "dump":
		return []string{base + ".dump"}, imageTool(ctx, "/sbin/dump", "-0Raf", base+".dump", raw)
	case "rawdisk":
		return []string{base + ".img"}, os.Rename(raw, base+".img")
	case "rawfirmware":
		return []string{base + ".raw"}, os.Rename(raw, base+".raw")
	default:
		if err = b.gpt(ctx, raw, base+".img", false); err != nil {
			return nil, err
		}
		files := []string{base + ".img"}
		if media == "firmware" {
			files = append(files, base+"-upgrade.img")
			err = os.Rename(raw, base+"-upgrade.img")
		}
		return files, err
	}
}
