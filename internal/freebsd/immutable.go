package freebsd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"poudriere/internal/config"
)

var systemPaths = []string{"/bin", "/lib", "/libexec", "/rescue", "/usr/bin", "/usr/include", "/usr/lib", "/usr/lib32", "/usr/libdata", "/usr/libexec", "/usr/obj", "/usr/sbin", "/usr/share", "/usr/tests"}

func readOnlyPaths(c config.Settings) []string {
	paths := slices.Clone(c.NullfsPaths)
	if c.Immutable == "nullfs" {
		paths = append(paths, systemPaths...)
		paths = append(paths, "/boot")
		if c.CacheStatic == "" {
			paths = append(paths, "/sbin")
		}
	}
	slices.Sort(paths)
	return slices.Compact(paths)
}

// Operate before any nullfs or devfs mounts are attached. All paths
// receiving file flags must be private copies beneath this worker root.
func (p *Pool) protectBase(ctx context.Context, root string) error {
	paths := append(slices.Clone(systemPaths), "/sbin")
	args := []string{"-R", "-P", "schg"}
	for _, path := range paths {
		dir := root + path
		if _, e := os.Lstat(dir); os.IsNotExist(e) {
			continue
		}
		if real, e := realDir(dir); e != nil || real != dir {
			return fmt.Errorf("unexpected base path %s", dir)
		}
		args = append(args, dir)
	}
	if len(args) == 3 {
		return nil
	}
	return p.cmd(ctx, os.Stderr, os.Stderr, "/bin/chflags", args...)
}

func (l *Layout) baseMount(src, dst, root string) bool {
	path, ok := strings.CutPrefix(dst, root)
	if ok && path == "/usr/src" && l.Source != "" {
		return src == l.Source
	}
	return ok && src == l.Base+path && slices.Contains(readOnlyPaths(l.Settings), path)
}

func validateBasePaths(paths []string) error {
	for i, path := range paths {
		if !filepath.IsAbs(path) || path == "/" || filepath.Clean(path) != path || strings.ContainsAny(path, " \t\n\\") {
			return fmt.Errorf("invalid NULLFS_PATHS directory %q", path)
		}
		for _, parent := range paths[:i] {
			if strings.HasPrefix(path, parent+"/") {
				return fmt.Errorf("nested NULLFS_PATHS directory %q", path)
			}
		}
	}
	return nil
}
