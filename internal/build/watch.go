package build

import (
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"strings"
)

// Revision checks directory entries and small metadata, never the contents
// of the port lists. A history view watches membership and the active build
// of each master. No background poller is needed when nobody is connected.
func (s *Store) Revision(master, name string) (uint64, error) {
	h := fnv.New64a()
	stamp := func(r *os.Root, file string) {
		if fi, err := r.Stat(file); err == nil {
			fmt.Fprintf(h, "%q %d %d\n", file, fi.ModTime().UnixNano(), fi.Size())
		}
	}
	if name != "" {
		r, resolved, err := s.openBuild(master, name)
		if err != nil {
			return 0, err
		}
		defer r.Close()
		fmt.Fprintln(h, resolved)
		files, err := fs.ReadDir(r.FS(), ".")
		if err != nil {
			return 0, err
		}
		for _, f := range files {
			key := f.Name()
			if key == ".poudriere.snap_now" || key == ".poudriere.snap_elapsed" {
				continue
			}
			if (strings.HasPrefix(key, ".poudriere.") && !strings.HasSuffix(key, "%")) || key == ".data.json" || key == ".data.mini.json" {
				stamp(r, key)
			}
		}
		return h.Sum64(), nil
	}
	watch := func(m string) error {
		r, err := dir(s.root, m)
		if err != nil {
			return err
		}
		defer r.Close()
		b := resolve(r, "latest")
		fmt.Fprintf(h, "%q %q\n", m, b)
		stamp(r, ".")
		if b != "" {
			for _, k := range categories {
				stamp(r, b+"/.poudriere.stats_"+k)
				stamp(r, b+"/.poudriere.ports."+k)
			}
			stamp(r, b+"/.data.mini.json")
			stamp(r, b+"/.poudriere.status")
		}
		return nil
	}
	if master != "" {
		err := watch(master)
		return h.Sum64(), err
	}
	entries, err := fs.ReadDir(s.root.FS(), ".")
	if err != nil {
		return 0, err
	}
	for _, e := range entries {
		if e.IsDir() && Valid(e.Name()) {
			_ = watch(e.Name())
		}
	}
	return h.Sum64(), nil
}
