package build

import (
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"strings"
)

// Revision uses one transaction cursor per master for indexed views.
// Legacy trees have no cursor and still need file timestamps.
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
	if master != "" {
		return s.masterRevision(master)
	}
	names, err := s.masters()
	if err != nil {
		return 0, err
	}
	revisions := make([]uint64, len(names))
	parallelMasters(names, func(i int, name string) { revisions[i], _ = s.masterRevision(name) })
	for i, name := range names {
		fmt.Fprintf(h, "%q %d\n", name, revisions[i])
	}
	return h.Sum64(), nil
}

func (s *Store) masterRevision(master string) (uint64, error) {
	r, err := dir(s.root, master)
	if err != nil {
		return 0, err
	}
	defer r.Close()
	h := fnv.New64a()
	// The alias remains externally switchable, including by logclean.
	latest := resolve(r, "latest")
	fmt.Fprintf(h, "%q %q\n", master, latest)
	if db := s.reader(master); db != nil {
		if tx, err := db.Begin(); err == nil {
			var revision int64
			if tx.QueryRow("SELECT revision FROM history_state").Scan(&revision) == nil {
				fmt.Fprintf(h, "db %d\n", revision)
				if s.covered(master, r, tx) {
					tx.Rollback()
					return h.Sum64(), nil
				}
			}
			tx.Rollback()
		}
	}
	if st, e := r.Stat("."); e == nil {
		fmt.Fprintln(h, st.ModTime().UnixNano())
	}
	if latest != "" {
		if rev, e := s.Revision(master, latest); e == nil {
			fmt.Fprintln(h, rev)
		}
	}
	return h.Sum64(), nil
}
