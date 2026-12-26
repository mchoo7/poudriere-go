package freebsd

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"poudriere/internal/build"
)

// PublishedPath is the path consumers see after publication. Even flat
// repositories are assembled privately, outside the live All directory.
func (r *Repository) PublishedPath() string {
	if r.flat {
		return r.root
	}
	return r.dir
}

func (r *Repository) prior() (string, error) {
	link, e := os.Readlink(filepath.Join(r.root, ".latest"))
	if os.IsNotExist(e) {
		if st, err := os.Lstat(filepath.Join(r.root, "All")); err == nil {
			if !st.IsDir() {
				return "", errors.New("unexpected flat repository directory")
			}
			return r.root, nil
		} else if !os.IsNotExist(err) {
			return "", err
		}
		if r.flat {
			return r.root, nil
		}
		return "", nil
	}
	if e != nil {
		return "", e
	}
	if !strings.HasPrefix(link, ".real_") || !build.Valid(strings.TrimPrefix(link, ".real_")) {
		return "", errors.New("invalid repository link")
	}
	path := filepath.Join(r.root, link)
	if d, e := realDir(path); e != nil || d != path {
		return "", errors.New("invalid repository directory")
	}
	return path, nil
}

func repoMetadata(name string) bool {
	switch name {
	case ".jailversion", ".buildname", "meta", "meta.conf", "meta.pkg", "meta.txz", "meta.tzst", "packagesite.pkg", "packagesite.txz", "packagesite.tzst", "data.pkg", "data.txz", "data.tzst", "filesite.pkg", "filesite.txz", "filesite.tzst":
		return true
	}
	return false
}

// Link only complete, verified outputs into the live directory. Copy
// symlinks verbatim only when they reference another published file.
// Installation is per file, with metadata last. The staging directory
// remains resumable until the last rename succeeds.
func (r *Repository) publishFlat() error {
	if _, e := r.prior(); e != nil {
		return e
	}
	root, e := os.OpenRoot(r.root)
	if e != nil {
		return e
	}
	defer root.Close()
	staged, e := root.OpenRoot(r.generation)
	if e != nil {
		return e
	}
	defer staged.Close()
	// Respect the admin's directory structure. Never replace directories
	// through links or clear a directory containing unrelated files.
	dirs := []string{"All", "All/Hashed", "Latest"}
	for _, dir := range dirs {
		for _, tree := range []*os.Root{root, staged} {
			st, err := tree.Lstat(dir)
			if os.IsNotExist(err) {
				continue
			}
			if err != nil || !st.IsDir() {
				return fmt.Errorf("unsafe package directory %s", dir)
			}
		}
	}
	files := map[string]bool{}
	var paths []string
	add := func(path string) {
		if !files[path] {
			paths = append(paths, path)
			files[path] = true
		}
	}
	if r.keepUnknown {
		items, err := os.ReadDir(filepath.Join(r.dir, "All"))
		if err != nil && !os.IsNotExist(err) {
			return err
		}
		for _, item := range items {
			if _, known := archiveName(item.Name()); !known && item.Type().IsRegular() {
				add("All/" + item.Name())
			}
		}
	}
	for pkg := range r.current {
		src := "All/" + pkg + ".pkg"
		st, err := staged.Lstat(src)
		if err != nil {
			return err
		}
		if st.Mode()&os.ModeSymlink != 0 {
			target, err := staged.Readlink(src)
			if err != nil || !hashedAlias(pkg, target) {
				return fmt.Errorf("invalid package alias %s", src)
			}
			add("All/" + target)
		}
		add(src)
	}
	for _, name := range []string{"Latest/pkg.pkg", "Latest/pkg-devel.pkg"} {
		if _, err := staged.Lstat(name); err == nil {
			add(name)
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	entries, e := os.ReadDir(r.dir)
	if e != nil {
		return e
	}
	for _, entry := range entries {
		if repoMetadata(entry.Name()) {
			add(entry.Name())
		}
	}
	// Match committed job digests before replacing even the first live
	// archive. Keep the receipt private until every file is installed.
	const marker = ".flat-records.json"
	if e = r.save(filepath.Join(r.dir, marker)); e != nil {
		return e
	}
	for _, path := range paths {
		if err := root.MkdirAll(filepath.Dir(path), 0755); err != nil {
			return err
		}
		st, e := staged.Lstat(path)
		if e != nil {
			return e
		}
		tmp := r.generation + "/.installing"
		if e = root.Remove(tmp); e != nil && !os.IsNotExist(e) {
			return e
		}
		switch {
		case st.Mode().IsRegular():
			e = root.Link(r.generation+"/"+path, tmp)
		case st.Mode()&os.ModeSymlink != 0:
			target, err := staged.Readlink(path)
			if err != nil || filepath.IsAbs(target) || !files[filepath.Join(filepath.Dir(path), target)] {
				return fmt.Errorf("invalid repository alias %s", path)
			}
			e = root.Symlink(target, tmp)
		default:
			return fmt.Errorf("invalid repository output %s", path)
		}
		if e != nil {
			return e
		}
		if e = root.Rename(tmp, path); e != nil {
			return e
		}
	}
	for _, dir := range dirs {
		existing, err := os.ReadDir(filepath.Join(r.root, dir))
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		for _, entry := range existing {
			path := dir + "/" + entry.Name()
			pkg, isPackage := archiveName(entry.Name())
			if files[path] || entry.IsDir() || !isPackage || !build.Valid(pkg) {
				continue
			}
			if dir == "Latest" && pkg != "pkg" && pkg != "pkg-devel" {
				continue
			}
			if dir == "All/Hashed" && !strings.Contains(pkg, "~") {
				continue
			}
			if e = root.Remove(path); e != nil {
				return e
			}
		}
	}
	for _, dir := range []string{"All/Hashed", "All", "Latest", "."} {
		if e = syncDirectory(filepath.Join(r.root, dir)); e != nil && !os.IsNotExist(e) {
			return e
		}
	}
	if e = root.Rename(r.generation+"/"+marker, marker); e != nil {
		return e
	}
	if e = syncDirectory(r.root); e != nil {
		return e
	}
	if e = os.Remove(r.state); e != nil && !os.IsNotExist(e) {
		return e
	}
	return root.RemoveAll(r.generation)
}

func hashedAlias(pkg, target string) bool {
	return filepath.Clean(target) == target && filepath.Dir(target) == "Hashed" && strings.HasPrefix(filepath.Base(target), pkg+"~") && strings.HasSuffix(target, ".pkg")
}
