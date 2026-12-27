package cli

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

func (a treeCommand) updateJail(ctx context.Context, mnt, method string) (int, error) {
	c, dir, f := a.settings, a.dir, a.flags
	var err error
	version, arch := field(dir, "version"), field(dir, "arch")
	if field(dir, "kernel") != "" && !f.has('K') {
		f['K'] = []string{field(dir, "kernel")}
	}
	if field(dir, "pkgbase") == "1" {
		f['B'] = []string{""}
	}
	switch {
	case method == "freebsdci" || strings.HasPrefix(method, "url="):
		dataset, owned := ownedTree(c, dir, mnt, method)
		if !owned {
			return 1, fmt.Errorf("cannot verify ownership of %s", mnt)
		}
		if src := field(dir, "srcpath"); src != "" {
			f['S'] = []string{src}
		}
		err = replaceRelease(ctx, mnt, dataset, func(stage string) error {
			return populateJail(ctx, c, f, stage, method, version, arch)
		})
	case method == "pkgbase":
		err = pkgbase(ctx, f, mnt, version, arch, method, true)
	case sourceJail(method):
		err = updateSource(ctx, c, f, dir, mnt, method, arch)
	case method == "null":
		return 1, errors.New("update imported directories at their source")
	case method == "portsnap":
		err = runTool(ctx, "portsnap", "-p", mnt, "fetch", "update")
	case method == "http" || method == "ftp" || method == "ftp-archive":
		err = updateRelease(ctx, dir, mnt, version, arch, f.get('t'))
	default:
		return 1, fmt.Errorf("cannot update method %q in place", method)
	}
	if err == nil {
		err = a.touch()
	}
	return result(err)
}
