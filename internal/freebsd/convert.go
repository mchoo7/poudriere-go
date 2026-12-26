package freebsd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
)

func publishedEntry(name string) bool {
	return name == "All" || name == "Latest" || repoMetadata(name)
}

// Switch layouts only after a complete generation exists. Preserve the
// original flat tree as a separate, unowned generation. The reverse switch
// retains the old generation and replaces only links we recognize.
func (r *Repository) switchLayout() (err error) {
	staging, err := os.MkdirTemp(r.root, ".switch-")
	if err != nil {
		return err
	}
	if r.flat {
		defer os.Remove(staging)
	} else {
		defer os.RemoveAll(staging)
	}
	if r.flat {
		// Apply the ordinary flat-file validation and filtering to an empty
		// destination, before touching a single public path.
		temp := *r
		temp.root = staging
		temp.dir = filepath.Join(staging, r.generation)
		temp.state = filepath.Join(staging, ".cache")
		if err = os.Rename(r.dir, temp.dir); err != nil {
			return err
		}
		if err = temp.publishFlat(); err != nil {
			return errors.Join(err, os.Rename(temp.dir, r.dir))
		}
	} else {
		entries, e := os.ReadDir(r.dir)
		if e != nil {
			return e
		}
		for _, entry := range entries {
			name := entry.Name()
			if publishedEntry(name) {
				if err = os.Symlink(".latest/"+name, filepath.Join(staging, name)); err != nil {
					return err
				}
			}
		}
		if err = os.Symlink(r.generation, filepath.Join(staging, ".latest")); err != nil {
			return err
		}
	}
	entries, err := os.ReadDir(r.root)
	if err != nil {
		return err
	}
	var old []string
	for _, entry := range entries {
		name := entry.Name()
		if name == ".latest" && r.flat {
			old = append(old, name)
			continue
		}
		if name == ".flat-records.json" && !r.flat && entry.Type().IsRegular() {
			old = append(old, name)
			continue
		}
		if !publishedEntry(name) {
			continue
		}
		if r.flat {
			dest, e := os.Readlink(filepath.Join(r.root, name))
			if e != nil || dest != ".latest/"+name {
				return fmt.Errorf("refusing to replace %s", name)
			}
		} else if repoMetadata(name) && entry.Type()&os.ModeSymlink != 0 {
			dest, e := os.Readlink(filepath.Join(r.root, name))
			if e != nil || !repoMetadata(dest) {
				return fmt.Errorf("invalid metadata alias %s", name)
			}
		} else if !(entry.IsDir() && (name == "All" || name == "Latest") || entry.Type().IsRegular() && repoMetadata(name)) {
			return fmt.Errorf("unexpected flat repository entry %s", name)
		}
		old = append(old, name)
	}
	next, err := os.ReadDir(staging)
	if err != nil {
		return err
	}
	for _, entry := range next {
		name := entry.Name()
		if !slices.Contains(old, name) {
			if _, e := os.Lstat(filepath.Join(r.root, name)); !os.IsNotExist(e) {
				return fmt.Errorf("existing repository path %s", name)
			}
		}
	}
	backup, err := os.MkdirTemp(r.root, ".real_import-")
	if err != nil {
		return err
	}
	if err = os.Chmod(backup, 0755); err != nil {
		return err
	}
	type move struct{ from, to string }
	var undo []move
	rename := func(from, to, name string) error {
		src, dst := filepath.Join(from, name), filepath.Join(to, name)
		if e := os.Rename(src, dst); e != nil {
			return e
		}
		undo = append(undo, move{dst, src})
		return nil
	}
	defer func() {
		if err != nil {
			for _, op := range slices.Backward(undo) {
				err = errors.Join(err, os.Rename(op.from, op.to))
			}
		}
	}()
	for _, name := range old {
		if err = rename(r.root, backup, name); err != nil {
			return err
		}
	}
	for _, entry := range next {
		if err = rename(staging, r.root, entry.Name()); err != nil {
			return err
		}
	}
	if r.flat {
		// The backup consists entirely of detached symlinks.
		_ = os.RemoveAll(backup)
		_ = os.Remove(r.state)
	}
	return nil
}
