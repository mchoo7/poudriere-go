package cli

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/config"
	"poudriere/internal/freebsd"
)

func selectors(o config.Options, f flags) (config.Options, error) {
	o.Jail = f.get('j')
	o.Tree = cmp.Or(f.get('p'), "default")
	o.ImplicitTree = !f.has('p')
	o.Set = f.get('z')
	if !validName(o.Jail) || !validName(o.Tree) || o.Set != "" && !validSet(o.Set) {
		return o, errors.New("invalid jail, ports tree or set")
	}
	return o, nil
}

func foreach(ctx context.Context, o config.Options, args []string) (int, error) {
	// Upstream advertises -n in its usage but rejects it in getopts.
	f := flags{}
	all := true
	rest, err := getopts(args, "af:j:J:p:vz:", func(k byte, value string) error {
		f[k] = append(f[k], value)
		if k == 'a' || k == 'f' {
			all = k == 'a'
		}
		return nil
	})
	if err != nil || !f.has('j') {
		return usageError("foreachport", err)
	}
	o, err = selectors(o, f)
	if err != nil {
		return usageError("foreachport", err)
	}
	o.Verbose += len(f['v'])
	b := buildOptions{Options: o, started: time.Now()}
	c, err := o.Load()
	if err != nil {
		return 1, err
	}
	if absent(c.Registry, "jails", o.Jail) {
		return terminal(c.Colors).missingJail("foreachport", o.Jail)
	}
	if f.has('p') && absent(c.Registry, "ports", o.Tree) {
		return terminal(c.Colors).missingTree("foreachport", o.Tree, false)
	}
	if len(rest) == 0 {
		return usageError("foreachport", nil)
	}
	b.PrepareJobs = cmp.Or(c.PrepareJobs, cmp.Or(c.Workers, runtime.NumCPU())*5/4)
	if f.has('J') {
		n, prep, _ := strings.Cut(f.get('J'), ":")
		b.PrepareJobs, err = strconv.Atoi(cmp.Or(prep, n))
		if err != nil || b.PrepareJobs < 1 || b.PrepareJobs > 1248 {
			return 64, errors.New("invalid -J")
		}
	}
	b.All = all
	if !all {
		for _, path := range f['f'] {
			if err = readList(path, func(fields []string) {
				b.Origins = append(b.Origins, strings.TrimSuffix(strings.TrimPrefix(fields[0], "/"), "/"))
			}); err != nil {
				// mapfile_read_loop reports a missing file and continues
				// with the following lists.
				if os.IsNotExist(err) {
					absolute, _ := filepath.Abs(path)
					fmt.Fprintf(os.Stderr, "Error: (%d) /usr/local/share/poudriere/foreachport.sh:157:listed_ports:9558:_listed_ports:9625: fopen: %s: No such file or directory\n", os.Getpid(), absolute)
					continue
				}
				return 1, err
			}
		}
		slices.Sort(b.Origins)
		b.Origins = slices.Compact(b.Origins)
	}
	script, err := os.ReadFile(rest[0])
	if err != nil {
		path, _ := filepath.Abs(rest[0])
		return usageError("foreachport", fmt.Errorf("[00:00:00] Error: %s must be a readable file to run per port.", path))
	}
	pool, err := freebsd.RegisteredPool(o, c, 1)
	if err != nil {
		return 1, err
	}
	defer pool.Close()
	if err = pool.Trees(c.Registry, nil); err != nil {
		return 1, err
	}
	b.ui = terminal(c.Colors)
	warn := func(text string) {
		b.ui.notice("["+build.Duration(int(time.Since(b.started).Seconds()))+"]", b.ui.Warn, "Warning", text, false)
	}
	b.OnMove = func(from, to string) { warn(fmt.Sprintf("MOVED: %s renamed to %s", from, to)) }
	fmt.Fprintln(os.Stderr, "[00:00:00] Gathering all expected packages")
	err = pool.WithPortScript(ctx, script, b.jailHooks(ctx, c), func() error {
		hook := b.hooks(ctx, c, c.PackageDir(o.Master()))
		return hookStage(hook, "foreachport", func() error {
			return pool.Foreach(ctx, b.Selection, rest[1:], b.msg, warn)
		})
	})
	var failed *freebsd.PortScriptError
	if errors.As(err, &failed) && ctx.Err() == nil {
		if failed.Missing != "" {
			b.ui.notice("["+build.Duration(int(time.Since(b.started).Seconds()))+"]", b.ui.Error, "Error", "Nonexistent origin listed: "+b.ui.Port+failed.Missing+b.ui.Reset, false)
		}
		return b.ui.diagnostic(1, "foreachport", "168", "Fatal errors encountered processing ports", false)
	}
	return result(err)
}

func imageCommand(ctx context.Context, o config.Options, args []string) (code int, err error) {
	f, rest, err := parseFlags(args, "A:bB:c:C:f:h:i:j:m:n:o:p:P:R:s:S:t:vw:X:z:")
	if err != nil || len(rest) != 0 || !f.has('j') {
		return usageError("image", err)
	}
	o, err = selectors(o, f)
	if err != nil {
		return usageError("image", err)
	}
	name, host, kind := cmp.Or(f.get('n'), "poudriereimage"), cmp.Or(f.get('h'), "poudriere-image"), f.get('t')
	if !validName(name) || !validName(host) {
		return 64, errors.New("invalid image or host name")
	}
	c, err := o.Load()
	if err != nil {
		return 1, err
	}
	for _, input := range []struct {
		flag              byte
		location, message string
		dir               bool
	}{
		{'c', "312", "No such extract directory: ", true},
		{'f', "323", "No such package list: ", false},
		{'m', "338", "No such miniroot overlay directory: ", true},
		{'P', "359", "No such package list: ", false},
		{'X', "394", "No such exclude list ", false},
	} {
		if !f.has(input.flag) || input.flag == 'f' && f.get(input.flag) == "-" {
			continue
		}
		path, e := filepath.Abs(f.get(input.flag))
		if e != nil {
			return 1, e
		}
		info, e := os.Stat(path)
		if e != nil || input.dir && !info.IsDir() {
			return terminal(c.Colors).diagnostic(1, "image", input.location, input.message+path, false)
		}
		if input.dir || input.flag == 'X' {
			if path, e = filepath.EvalSymlinks(path); e != nil {
				return 1, e
			}
		}
		f[input.flag] = []string{path}
	}
	switch kind {
	case "iso", "hybridiso", "iso+mfs", "iso+zmfs", "usb", "usb+mfs", "usb+zmfs", "rawdisk", "zrawdisk", "tar", "firmware", "rawfirmware", "dump", "zsnapshot", "zfs", "zfs+gpt", "zfs+raw", "zfs+send", "zfs+send+full", "zfs+send+be", "zfs+send+full+be":
	case "":
		return terminal(c.Colors).diagnostic(1, "image", "433", "Missing -t option", false)
	default:
		return terminal(c.Colors).diagnostic(1, "image", "380", "invalid mediatype: "+kind, false)
	}
	if f.has('S') && !validName(f.get('S')) || f.has('i') && !f.has('S') {
		return 1, errors.New("invalid or missing snapshot name (-S)")
	}
	if runtime.GOOS != "freebsd" {
		return 69, errors.New("image creation requires FreeBSD")
	}
	if absent(c.Registry, "jails", o.Jail) {
		return terminal(c.Colors).diagnostic(1, "image", "440", "The jail "+o.Jail+" does not exist", false)
	}
	pin, err := freebsd.PinRegistration(filepath.Join(c.Registry, "jails", o.Jail))
	if err != nil {
		return 1, err
	}
	defer pin.Close()
	base := field(filepath.Join(c.Registry, "jails", o.Jail), "mnt")
	if !filepath.IsAbs(base) || filepath.Clean(base) != base || base == "/" {
		return 1, errors.New("invalid jail template")
	}
	dest, err := filepath.Abs(cmp.Or(f.get('o'), filepath.Join(c.Data, "images")))
	if err != nil {
		return 1, err
	}
	if dest == base || strings.HasPrefix(dest, base+"/") {
		return 1, errors.New("output inside template")
	}
	if err = os.MkdirAll(dest, 0755); err != nil {
		return 1, err
	}
	dest, err = filepath.EvalSymlinks(dest)
	if err != nil {
		return 1, err
	}
	if real, e := filepath.EvalSymlinks(base); e != nil || real != base || dest == base || strings.HasPrefix(dest, base+"/") {
		return 1, errors.New("unsafe image template or destination")
	}
	work, err := os.MkdirTemp(dest, ".image-")
	if err != nil {
		return 1, err
	}
	defer func() {
		if e := removeManaged(context.Background(), work, ""); e != nil {
			err = errors.Join(err, e)
			code = 1
		}
	}()
	inMemory := c.TmpfsFor("image")
	if inMemory {
		if err = runTool(ctx, "/sbin/mount", c.TmpfsArgs(work)...); err != nil {
			return 1, err
		}
		defer func() {
			if e := runTool(context.Background(), "/sbin/umount", work); e != nil {
				err = errors.Join(err, e)
				code = 1
			}
		}()
	}
	root := work + "/world"
	arch := cmp.Or(field(filepath.Join(c.Registry, "jails", o.Jail), "arch"), runtime.GOARCH)
	before, after := cmp.Or(f.get('B'), c.ImagePre), cmp.Or(f.get('A'), c.ImagePost)
	if err = imageInputs(work, f.get('X'), c, o); err != nil {
		return 1, err
	}
	for _, dir := range []string{root, work + "/out"} {
		if err = os.Mkdir(dir, 0755); err != nil {
			return 1, err
		}
	}
	mainType, restType, ok := strings.Cut(kind, "+")
	if !ok {
		restType = kind
	}
	subType, remainder, ok := strings.Cut(restType, "+")
	if !ok {
		remainder = restType
	}
	installer := "install_world"
	if f.has('P') {
		installer = "install_world_from_pkgbase"
	}
	send := cmp.Or(c.SendFlags, "-Rec")
	if f.has('R') {
		send = "-" + strings.TrimPrefix(f.get('R'), "-")
	}
	swapFirst := "0"
	if f.has('b') {
		swapFirst = "1"
	}
	size, err := mediaSize(f.get('s'), false)
	if err != nil {
		return 1, err
	}
	swap, err := mediaSize(f.get('w'), true)
	if err != nil {
		return 1, err
	}
	image := freebsd.Image{Work: work, Root: root, Name: name, Arch: arch, Kind: kind, Zpool: c.Zpool}
	env := []string{
		"BASEFS=" + c.Base, "HOOKDIR=" + filepath.Join(c.Registry, "hooks"), "URL_BASE=" + c.URL,
		"WRKDIR=" + work, "WORLDDIR=" + root, "IMAGENAME=" + name, "OUTPUTDIR=" + dest, "HOSTNAME=" + host,
		"IMAGESIZE=" + size, "MEDIATYPE=" + kind, "JAILNAME=" + o.Jail, "PTNAME=" + o.Tree, "SETNAME=" + o.Set,
		"MASTERNAME=" + o.Master(), "mnt=" + base, "arch=" + arch, "host_arch=" + runtime.GOARCH, "POUDRIERE_DATA=" + c.Data, "SWAPSIZE=" + swap, "SWAPBEFORE=" + swapFirst,
		"MINIROOT=" + f.get('m'), "SNAPSHOT_NAME=" + f.get('S'), "ORIGIN_IMAGE=" + f.get('i'), "INSTALLWORLD=" + installer,
		"MAINMEDIATYPE=" + mainType, "SUBMEDIATYPE=" + subType, "MEDIAREMAINDER=" + remainder, "POUDRIERED=" + c.Registry,
		"ZFS_POOL_NAME=" + cmp.Or(c.ImagePool, "zroot"), "ZFS_BEROOT_NAME=" + cmp.Or(c.BERoot, "ROOT"), "ZFS_BOOTFS_NAME=" + cmp.Or(c.BootFS, "default"),
		"ZFS_COMPATIBILITY=" + cmp.Or(f.get('C'), c.Compatibility), "ZFS_SEND_FLAGS=" + send,
		"PACKAGELIST=" + f.get('f'), "PKGBASELIST=" + f.get('P'), "EXTRADIR=" + f.get('c'), "EXCLUDELIST=" + f.get('X'), "excludelist=" + work + "/excludelist",
	}
	var disk string
	defer func() {
		// A pre-script can exit after attaching a disk, before its first
		// request to Go. Only release devices backed by this private workdir.
		if disk != "" || err != nil && before != "" {
			if e := cleanupImageDisk(work); e != nil {
				err = errors.Join(err, e)
				code = 1
			}
		}
	}()
	err = imageScripts(ctx, o, before, after, env, func(step *imagePreparation) error {
		v := step.vars
		if real, e := filepath.EvalSymlinks(root); e != nil || real != root {
			return errors.New("unsafe image staging path")
		}
		switch step.stage {
		case "esp":
			n, e := strconv.Atoi(v["_esp_size"])
			if e != nil || n < 1 {
				return errors.New("invalid ESP size")
			}
			return image.MakeESP(ctx, v["_esp_path"], n, v["_esp_loader"])
		case "cleanup":
			if e := cleanupImageDisk(work); e != nil {
				return e
			}
			disk = ""
			return nil
		case "rawdisk":
			if kind != "rawdisk" || disk != "" {
				return errors.New("unexpected rawdisk_prepare")
			}
			var e error
			disk, e = prepareRawDisk(ctx, work, name, v["IMAGESIZE"])
			step.reply = disk
			return e
		}
		if md := v["md"]; md != "" {
			if kind != "rawdisk" || disk != "" && disk != md {
				return fmt.Errorf("unexpected custom image device %s", md)
			}
			if e := verifyImageDisk(ctx, work, md); e != nil {
				return e
			}
			disk = md
		}
		switch step.stage {
		case "install_world", "install_world_from_pkgbase":
			source := base
			if step.stage == "install_world_from_pkgbase" {
				source = work + "/pkgbase"
				if e := imageBase(ctx, c, o, base, source, arch, v["PKGBASELIST"]); e != nil {
					return e
				}
			}
			if e := freebsd.CopyContents(ctx, source, root, work+"/excludelist"); e != nil {
				return e
			}
			if _, e := os.Stat(base + "/usr/src/Makefile"); e == nil && source == base {
				return runTool(ctx, "/usr/bin/make", "-s", "-C", base+"/usr/src", "DESTDIR="+root, "BATCH_DELETE_OLD_FILES=yes", "SRCCONF="+work+"/src.conf", "delete-old", "delete-old-libs")
			}
			return nil
		case "configure":
			return configureImage(ctx, c, o, work, root, v)
		case "generate":
			image.Size, image.Swap, image.SwapFirst = v["IMAGESIZE"], v["SWAPSIZE"], v["SWAPBEFORE"] == "1"
			image.Miniroot, image.Origin, image.Snapshot = v["MINIROOT"], v["ORIGIN_IMAGE"], v["SNAPSHOT_NAME"]
			image.PoolName, image.BERoot, image.BootFS = v["ZFS_POOL_NAME"], v["ZFS_BEROOT_NAME"], v["ZFS_BOOTFS_NAME"]
			image.Compatibility, image.Replication = v["ZFS_COMPATIBILITY"], v["ZFS_SEND_FLAGS"]
			if image.Snapshot != "" && !validName(image.Snapshot) {
				return errors.New("invalid snapshot name")
			}
			return nil
		}
		return errors.New("unknown image script request")
	})
	if err != nil {
		return 1, err
	}
	if disk != "" {
		if err = finishRawDisk(root, name); err != nil {
			return 1, err
		}
		err = releaseImageDisk(work, disk)
		disk = ""
		if err != nil {
			return 1, err
		}
		out := filepath.Join(dest, name+".img")
		if err = publishImage(ctx, work+"/raw.img", out, inMemory); err != nil {
			return 1, err
		}
		fmt.Println("Image available at:", out)
		return 0, nil
	}
	files, err := image.Generate(ctx)
	if err != nil {
		return 1, err
	}
	for _, file := range files {
		out := filepath.Join(dest, filepath.Base(file))
		if err = publishImage(ctx, file, out, inMemory); err != nil {
			return 1, err
		}
		fmt.Println("Image available at:", out)
	}
	return 0, nil
}

func imageBase(ctx context.Context, c config.Settings, o config.Options, base, root, arch, list string) error {
	b := buildOptions{}
	if err := b.list(list); err != nil {
		return err
	}
	if len(b.Origins) == 0 {
		return errors.New("empty pkgbase list")
	}
	version := field(filepath.Join(c.Registry, "jails", o.Jail), "version")
	major, _, _ := strings.Cut(version, ".")
	_, cpu := freebsd.Arch(arch)
	if !validName(major) || !validName(cpu) {
		return errors.New("invalid jail ABI")
	}
	repo := filepath.Join(c.Data, "images", o.Jail+"-repo", "FreeBSD:"+major+":"+cpu, "latest")
	conf, err := json.Marshal(map[string]any{"local": map[string]any{"url": "file://" + repo, "enabled": true}})
	if err != nil {
		return err
	}
	dir := root + "/etc/pkg"
	if err = os.MkdirAll(dir, 0755); err != nil {
		return err
	}
	if err = os.WriteFile(dir+"/FreeBSD-base.conf", conf, 0644); err != nil {
		return err
	}
	args := []string{"-o", "ABI_FILE=" + base + "/usr/lib/crt1.o", "-o", "REPOS_DIR=" + dir, "-r", root, "install", "-y", "-r", "local", "--"}
	if err = runTool(ctx, "/usr/sbin/pkg", append(args, b.Origins...)...); err != nil {
		return err
	}
	return os.Remove(dir + "/FreeBSD-base.conf")
}
