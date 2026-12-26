package freebsd

import (
	"debug/elf"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"poudriere/internal/config"
)

func cachePath(c config.Settings) string {
	if c.CacheStatic != "" {
		return "/.ccache"
	}
	return c.CachePrefix
}

func validateCCache(c config.Settings) error {
	if c.CacheStatic == "" {
		return nil
	}
	if !filepath.IsAbs(c.CacheStatic) || filepath.Clean(c.CacheStatic) != c.CacheStatic || c.CachePrefix == "/.ccache" {
		return errors.New("invalid CCACHE_STATIC_PREFIX or CCACHE_JAIL_PREFIX")
	}
	bin := filepath.Join(c.CacheStatic, "bin/ccache")
	file, err := elf.Open(bin)
	if err != nil {
		return err
	}
	defer file.Close()
	for _, prog := range file.Progs {
		if prog.Type == elf.PT_INTERP {
			return fmt.Errorf("%s is not statically linked", bin)
		}
	}
	return nil
}

// Keep executables in the private jail copy, separate from the writable
// cache. Only the jail runs the supplied link maintenance script.
func installCCache(c config.Settings, root string) error {
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	prefix := strings.TrimPrefix(c.CachePrefix, "/")
	for _, path := range []string{"bin/ccache", "bin/ccache-update-links", "libexec/ccache/world/ccache"} {
		dst := filepath.Join(prefix, path)
		if err = r.MkdirAll(filepath.Dir(dst), 0755); err != nil {
			return err
		}
		data, e := os.ReadFile(filepath.Join(c.CacheStatic, path))
		if e != nil {
			return e
		}
		if path == "bin/ccache-update-links" {
			data = regexp.MustCompile("(?m)^PREFIX=.*$").ReplaceAllLiteral(data, []byte("PREFIX="+c.CachePrefix))
		}
		if e = r.Remove(dst); e != nil && !os.IsNotExist(e) {
			return e
		}
		if e = r.WriteFile(dst, data, 0555); e != nil {
			return e
		}
	}
	if err = r.Remove("sbin/ccache-update-links"); err != nil && !os.IsNotExist(err) {
		return err
	}
	return r.Symlink("../"+prefix+"/bin/ccache-update-links", "sbin/ccache-update-links")
}
