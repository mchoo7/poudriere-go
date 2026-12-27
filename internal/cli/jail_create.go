package cli

import (
	"cmp"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"poudriere/internal/config"
	"poudriere/internal/freebsd"
)

func (a treeCommand) createJail(ctx context.Context) (int, error) {
	f, op, c, name := a.flags, a.op, a.settings, a.name
	method := f.get('m')
	if f.get('v') == "" && method != "null" && !strings.HasPrefix(method, "src=") && !strings.HasPrefix(method, "git") {
		return usageError(op, errors.New("specify a version with -v"))
	}
	if _, err := os.Lstat(a.dir); !os.IsNotExist(err) {
		return terminal(c.Colors).diagnostic(2, op, "jail already exists: "+name, false)
	}
	if method == "null" && f.get('M') == "" {
		return terminal(c.Colors).diagnostic(64, op, "-m null requires -M to specify the existing jail root", false)
	}
	if a.remote {
		return forward(ctx, c, a.kind, a.args, false)
	}
	start := time.Now()
	method = treeMethod(f, "http")
	machine := runtime.GOARCH
	switch machine {
	case "arm64":
		machine = "arm64.aarch64"
	case "386":
		machine = "i386"
	}
	arch := cmp.Or(f.get('a'), machine)
	version := f.get('v')

	if e := checkSourceFlags(f, method); e != nil {
		return 64, e
	}
	if method == "null" {
		src := cmp.Or(f.get('S'), filepath.Join(f.get('M'), "usr/src"))
		v, err := sourceRelease(src)
		if err != nil {
			return 1, err
		}
		if v != "" {
			version = v
		}
	} else if version == "" {
		switch {
		case strings.HasPrefix(method, "git"):
			version = "main"
		case strings.HasPrefix(method, "src="):
			version = "src"
		}
	}
	if !validBranch(version) || !validName(arch) {
		return usageError("jail create", errors.New("specify a valid -v version and architecture"))
	}
	return a.createTree(ctx, start, method, map[string]string{"arch": arch, "version": version})
}

func jailMetadata(f flags, method string, meta map[string]string) error {
	meta["pkgbase"] = "0"
	if f.has('B') {
		meta["pkgbase"] = "1"
	}
	if f.has('K') {
		meta["kernel"] = f.get('K')
	}
	if key, _, has := strings.Cut(method, "="); has && (key == "tar" || key == "pkgbase") {
		meta["method"] = key
	}
	if f.has('S') {
		src, e := filepath.Abs(f.get('S'))
		if e != nil {
			return e
		}
		src, e = filepath.EvalSymlinks(src)
		if e != nil {
			return e
		}
		if st, e := os.Stat(src); e != nil || !st.IsDir() || src == "/" {
			return fmt.Errorf("invalid source directory %q", src)
		}
		meta["srcpath"] = src
	}
	return nil
}

func populateJail(ctx context.Context, c config.Settings, f flags, mnt, method, version, arch string) error {
	switch {
	case method == "pkgbase" || strings.HasPrefix(method, "pkgbase="):
		return pkgbase(ctx, f, mnt, version, arch, method, false)
	case strings.HasPrefix(method, "tar="):
		path := strings.TrimPrefix(method, "tar=")
		return runTool(ctx, "/usr/bin/tar", "-xf", path, "-C", mnt)
	case method == "http" || method == "ftp" || method == "ftp-archive" || method == "freebsdci" || strings.HasPrefix(method, "url="):
		machine, cpu := freebsd.Arch(arch)
		host := strings.TrimRight(c.FreeBSDHost, "/")
		kind := "releases"
		if strings.Contains(version, "STABLE") || strings.Contains(version, "CURRENT") {
			kind = "snapshots"
		}
		root := fmt.Sprintf("%s/%s/%s/%s/%s", host, kind, machine, cpu, version)
		if method == "ftp-archive" {
			root = fmt.Sprintf("https://archive.freebsd.org/old-releases/%s/%s/%s", machine, cpu, version)
		}
		if method == "freebsdci" {
			root = fmt.Sprintf("https://artifact.ci.freebsd.org/snapshot/%s/latest_tested/%s/%s", version, machine, cpu)
		}
		if strings.HasPrefix(method, "url=") {
			root = strings.TrimRight(strings.TrimPrefix(method, "url="), "/")
		}
		return release(ctx, mnt, root, releaseSets(c, f))
	case strings.HasPrefix(method, "src=") || method == "src" || strings.HasPrefix(method, "git") || strings.HasPrefix(method, "svn"):
		src := f.get('S')
		if strings.HasPrefix(method, "src=") {
			src = strings.TrimPrefix(method, "src=")
		}
		if strings.HasPrefix(method, "git") || strings.HasPrefix(method, "svn") {
			src = filepath.Join(mnt, "usr/src")
			if err := os.MkdirAll(src, 0755); err != nil {
				return err
			}
			if err := checkout(ctx, c, f, method, version, src, true); err != nil {
				return err
			}
			f['b'] = []string{""}
		}
		if src == "" {
			src = "/usr/src"
		}
		return sourceWorld(ctx, c, f, src, mnt, arch)
	}
	return fmt.Errorf("unknown jail method %q", method)
}

func releaseSets(c config.Settings, f flags) []string {
	sets := []string{"base.txz", "games.txz"}
	if !c.NoSrc && !f.has('S') {
		sets = append(sets, "src.txz")
	}
	for _, item := range c.ExtraDists {
		sets = append(sets, item+".txz")
	}
	if !c.NoLib32 {
		sets = append(sets, "lib32.txz")
	}
	if f.has('K') {
		sets = append(sets, "kernel.txz")
	}
	return sets
}

func release(ctx context.Context, mnt, url string, sets []string) error {
	dir, err := os.MkdirTemp("", "poudriere-release-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	fetch := func(name string) error {
		return runTool(ctx, "/usr/bin/fetch", "-o", filepath.Join(dir, name), url+"/"+name)
	}
	if err = fetch("MANIFEST"); err != nil {
		return err
	}
	manifest := field(dir, "MANIFEST")
	seen := map[string]bool{}
	for _, name := range sets {
		if !validName(name) {
			return fmt.Errorf("invalid distribution name %q", name)
		}
		if seen[name] {
			continue
		}
		seen[name] = true
		var sum string
		for line := range strings.Lines(manifest) {
			parts := strings.Fields(line)
			if len(parts) >= 2 && parts[0] == name {
				sum = parts[1]
				break
			}
		}
		if name != "base.txz" && sum == "" {
			continue
		}
		if len(sum) != 64 {
			return fmt.Errorf("missing valid checksum for %s", name)
		}
		if err = fetch(name); err != nil {
			return err
		}
		path := filepath.Join(dir, name)
		file, err := os.Open(path)
		if err != nil {
			return err
		}
		h := sha256.New()
		_, err = io.Copy(h, file)
		file.Close()
		if err != nil {
			return err
		}
		if fmt.Sprintf("%x", h.Sum(nil)) != sum {
			return fmt.Errorf("%s checksum mismatch", name)
		}
		if err = runTool(ctx, "/usr/bin/tar", "-xf", path, "-C", mnt); err != nil {
			return err
		}
	}
	return nil
}

func (a treeCommand) installJail(ctx context.Context, method, mnt string, meta map[string]string) error {
	c, version, arch := a.settings, meta["version"], meta["arch"]
	if err := populateJail(ctx, c, a.flags, mnt, method, version, arch); err != nil {
		return err
	}
	if sourceJail(method) {
		info, e := worldMetadata(ctx, c, mnt, method)
		if e != nil {
			return e
		}
		for k, v := range info {
			meta[k] = v
		}
		version = meta["version"]
	}
	// Update before committing the registration so failures unwind the
	// installation together with its filesystem.
	if autoUpdateRelease(method, version) {
		if err := updateRelease(ctx, "", mnt, version, arch, ""); err != nil {
			return err
		}
	}
	return nil
}
