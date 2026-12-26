package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/config"
	"poudriere/internal/storage"
)

var errLogcleanBusy = errors.New("another logclean is busy")

func cleanLogs(ctx context.Context, c config.Settings, f flags, rest []string) error {
	var days, keep int
	var err error
	if len(rest) > 0 {
		days, err = strconv.Atoi(rest[0])
	}
	if f.has('N') {
		keep, err = strconv.Atoi(f.get('N'))
	}
	if err != nil || days < 0 || keep < 0 {
		return errors.New("invalid retention period")
	}
	pattern := cmp.Or(f.get('B'), "*")
	if _, err = filepath.Match(pattern, ""); err != nil {
		return err
	}
	root := filepath.Join(c.Data, "logs/bulk")
	start := time.Now()
	store, err := build.Open(root)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer store.Close()
	r, err := os.OpenRoot(root)
	if err != nil {
		return err
	}
	defer r.Close()
	lock, err := r.Open(".")
	if err != nil {
		return err
	}
	defer lock.Close()
	wait, _ := strconv.Atoi(f.get('w'))
	for {
		err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			break
		}
		if !errors.Is(err, syscall.EWOULDBLOCK) {
			return err
		}
		if time.Since(start) >= time.Duration(wait)*time.Second {
			return errLogcleanBusy
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	message(start, "Acquiring logclean lock... done")
	recovered := map[string]bool{}
	if !f.has('n') {
		pending, err := store.PendingCleanup()
		if err != nil {
			return err
		}
		for _, master := range pending {
			file, err := r.OpenFile(master+"/.build.lock", os.O_RDWR|syscall.O_NOFOLLOW, 0)
			if err != nil {
				return err
			}
			defer file.Close()
			if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); errors.Is(err, syscall.EWOULDBLOCK) {
				continue
			} else if err != nil {
				return err
			}
			if err = recoverLogCleanup(root, master); err != nil {
				return err
			}
			recovered[master] = true
		}
	}
	reason := "all builds"
	if f.has('N') {
		reason = fmt.Sprintf("builds over max of %d", keep)
	} else if days > 0 {
		reason = fmt.Sprintf("builds older than %d days", days)
	}
	reason += " in " + root + " (filtered)"
	list, err := store.List(true)
	if err != nil {
		return err
	}
	// The shell sorts build directory names before applying -N.
	if f.has('N') {
		slices.SortFunc(list, func(a, b build.Summary) int { return strings.Compare(b.Name, a.Name) })
	}
	var targets []string
	remove := map[string][]string{}
	seen := map[string]int{}
	for _, b := range list {
		match, _ := filepath.Match(pattern, b.Name)
		if !match || b.Active() || b.Status == "" || f.has('j') && b.Jail != f.get('j') || f.has('p') && b.Tree != f.get('p') || f.has('z') && !(b.Set == "" && f.get('z') == "0" || b.Set == f.get('z') && f.get('z') != "0") {
			continue
		}
		seen[b.Master]++
		if seen[b.Master] <= keep {
			continue
		}
		path := filepath.Join(b.Master, b.Name)
		st, e := r.Lstat(path)
		if e != nil || !st.IsDir() {
			continue
		}
		if days > 0 && int(time.Since(logBirth(st)).Hours()/24) < days {
			continue
		}
		remove[b.Master] = append(remove[b.Master], b.Name)
		targets = append(targets, path)
	}
	message(start, "Looking for %s... done", reason)
	message(start, "Acquiring latest-per-pkg lock... done")
	var locked []string
	for _, master := range slices.Sorted(maps.Keys(remove)) {
		if recovered[master] {
			locked = append(locked, master)
			continue
		}
		mode := os.O_RDONLY | syscall.O_NOFOLLOW
		if !f.has('n') {
			mode = os.O_CREATE | os.O_RDWR | syscall.O_NOFOLLOW
		}
		file, err := r.OpenFile(master+"/.build.lock", mode, 0600)
		if err == nil {
			defer file.Close()
			if err = syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
				if !errors.Is(err, syscall.EWOULDBLOCK) {
					return err
				}
				delete(remove, master)
				locked = append(locked, master+" (skipped)")
				continue
			}
		} else if !f.has('n') || !os.IsNotExist(err) {
			return err
		}
		locked = append(locked, master)
	}
	suffix := ""
	if len(locked) > 0 {
		suffix = " " + strings.Join(locked, " ")
	}
	message(start, "Acquiring build logs lock...%s done", suffix)
	targets = slices.DeleteFunc(targets, func(path string) bool { return len(remove[filepath.Dir(path)]) == 0 })
	del, err := confirmLogs(r, f, start, reason, targets)
	if err != nil {
		return err
	}
	masters := slices.Sorted(maps.Keys(remove))
	if del {
		for _, master := range masters {
			if err := ctx.Err(); err != nil {
				return err
			}
			if err = purgeLogs(store, root, master, remove[master]); err != nil {
				return err
			}
		}
		message(start, "Removing files... done")
	}
	if err = cleanLogIndexes(ctx, r, f, start, root); err != nil {
		return err
	}
	if f.has('n') {
		for _, action := range []string{"fix latest symlinks", "fix latest-done symlinks", "fix latest-per-pkg links", "remove builds with no logs", "rebuild HTML JSON files"} {
			message(start, "[Dry Run] Would %s...", action)
		}
	}
	if !del && len(recovered) == 0 {
		return nil
	}
	if del {
		for _, master := range masters {
			recovered[master] = true
		}
	}
	masters = slices.Sorted(maps.Keys(recovered))
	for _, master := range masters {
		if err = repairLogIndex(ctx, r, store, master); err != nil {
			return err
		}
	}
	message(start, "Rebuilding HTML JSON files...")
	for _, master := range masters {
		if err = build.Publish("jail", filepath.Join(root, master)); err != nil {
			return err
		}
		message(start, "Rebuilding HTML JSON for: %s... done", master)
	}
	if err = build.Publish("top", root); err != nil {
		return err
	}
	message(start, "Rebuilding HTML JSON for top-level... done")
	return nil
}

func recoverLogCleanup(root, master string) error {
	parent, err := os.OpenRoot(filepath.Join(root, master))
	if err != nil {
		return err
	}
	defer parent.Close()
	db, err := storage.Open(root, master, true)
	if err != nil {
		return err
	}
	defer db.Close()
	return build.ReconcileCleanup(db, parent)
}

func humanSize(size int64) string {
	human := ""
	for i, unit := range []string{"KiB", "MiB", "GiB", "TiB"} {
		scale := int64(1) << (10 * (i + 1))
		if size < scale {
			break
		}
		human = fmt.Sprintf("%.2f %s", float64(size)/float64(scale), unit)
	}
	return human
}

func confirmLogs(r *os.Root, f flags, start time.Time, reason string, paths []string) (bool, error) {
	if len(paths) == 0 {
		message(start, "No %s to cleanup.", reason)
		return false, nil
	}
	slices.Sort(paths)
	seen := map[[2]uint64]bool{}
	var size int64
	for _, path := range paths {
		err := fs.WalkDir(r.FS(), path, func(_ string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			info, err := d.Info()
			if err != nil {
				return err
			}
			st := info.Sys().(*syscall.Stat_t)
			key := [2]uint64{uint64(st.Dev), uint64(st.Ino)}
			if !seen[key] {
				size += int64(st.Blocks) * 512
				seen[key] = true
			}
			return nil
		})
		if err != nil {
			return false, err
		}
	}
	message(start, "Calculating size for found files... done")
	message(start, "These %s will be deleted:", reason)
	for _, path := range paths {
		fmt.Println(path)
	}
	message(start, "Removing these %d %s will free: %s", len(paths), reason, humanSize(size))
	if f.has('n') {
		message(start, "Dry run: not cleaning anything.")
		return false, nil
	}
	return f.has('y') || confirm("Proceed?"), nil
}

// A valid log has three names: the build, its master index and the global
// package index. New entries may still be in flight. Skip them for a minute.
func cleanLogIndexes(ctx context.Context, r *os.Root, f flags, start time.Time, root string) error {
	entries, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		return err
	}
	dirs := []string{"latest-per-pkg"}
	for _, entry := range entries {
		if entry.IsDir() && build.Valid(entry.Name()) {
			dirs = append(dirs, entry.Name()+"/latest-per-pkg")
		}
	}
	var stale, links, empty []string
	for _, dir := range dirs {
		if st, e := r.Lstat(dir); os.IsNotExist(e) {
			continue
		} else if e != nil {
			return e
		} else if !st.IsDir() {
			continue
		}
		err := fs.WalkDir(r.FS(), dir, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if err = ctx.Err(); err != nil {
				return err
			}
			if d.IsDir() {
				if dir == "latest-per-pkg" && path != dir {
					empty = append(empty, path)
				}
				return nil
			}
			if !strings.HasSuffix(d.Name(), ".log") {
				return nil
			}
			st, err := d.Info()
			if err != nil {
				return err
			}
			if st.Mode()&os.ModeSymlink != 0 {
				if _, err := r.Stat(path); os.IsNotExist(err) {
					links = append(links, path)
				}
			} else if st.Mode().IsRegular() && st.Sys().(*syscall.Stat_t).Nlink != 3 && time.Since(logBirth(st)) > time.Minute {
				stale = append(stale, path)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	reason := "detached latest-per-pkg logfiles in " + root + " (no filter)"
	message(start, "Looking for %s... done", reason)
	del, err := confirmLogs(r, f, start, reason, stale)
	if err != nil {
		return err
	}
	if f.has('n') {
		message(start, "[Dry Run] Would remove broken legacy latest-per-pkg symlinks (no filter)...")
		message(start, "[Dry Run] Would remove empty latest-per-pkg directories (no filter)...")
		return nil
	}
	if del {
		for _, path := range stale {
			st, e := r.Lstat(path)
			if os.IsNotExist(e) {
				continue
			}
			if e != nil {
				return e
			}
			if st.Mode().IsRegular() && st.Sys().(*syscall.Stat_t).Nlink != 3 && time.Since(logBirth(st)) > time.Minute {
				if err := r.Remove(path); err != nil {
					return err
				}
			}
		}
		message(start, "Removing files... done")
	}
	for _, path := range links {
		if _, err := r.Stat(path); os.IsNotExist(err) {
			if err := r.Remove(path); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	message(start, "Removing broken legacy latest-per-pkg symlinks (no filter)... done")
	for _, dir := range slices.Backward(empty) {
		if st, err := r.Lstat(dir); err == nil && st.IsDir() && time.Since(logBirth(st)) > time.Minute {
			if err = r.Remove(dir); err != nil && !errors.Is(err, syscall.ENOTEMPTY) && !os.IsNotExist(err) {
				return err
			}
		}
	}
	message(start, "Removing empty latest-per-pkg directories (no filter)... done")
	return nil
}

func repairLogIndex(ctx context.Context, r *os.Root, s *build.Store, master string) error {
	history, err := s.History(master)
	if err != nil {
		return err
	}
	seen := map[string]bool{}
	for _, b := range history {
		if err := ctx.Err(); err != nil {
			return err
		}
		path := filepath.Join(master, b.Name, "logs")
		if st, e := r.Lstat(path); os.IsNotExist(e) {
			continue
		} else if e != nil {
			return e
		} else if !st.IsDir() {
			continue
		}
		files, err := fs.ReadDir(r.FS(), path)
		if err != nil {
			return err
		}
		for _, f := range files {
			name := f.Name()
			pkg, ok := strings.CutSuffix(name, ".log")
			i := strings.LastIndexByte(pkg, '-')
			if !ok || seen[name] || !f.Type().IsRegular() || i < 1 || !build.Valid(pkg[:i]) || !build.Valid(pkg[i+1:]) {
				continue
			}
			seen[name] = true
			src := filepath.Join(path, name)
			for _, dst := range []string{filepath.Join(master, "latest-per-pkg", name), filepath.Join("latest-per-pkg", pkg[:i], pkg[i+1:], master+".log")} {
				if err := r.MkdirAll(filepath.Dir(dst), 0755); err != nil {
					return err
				}
				if err := r.Link(src, dst); err != nil && !os.IsExist(err) {
					return err
				}
			}
		}
	}
	return nil
}
