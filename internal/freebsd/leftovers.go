package freebsd

import (
	"context"
	"crypto/sha256"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
)

// Compare the jail after dependency installation to its state after
// deinstallation. The package database, build files and mounts are not
// part of the port's installation footprint.
type fileState struct {
	digest         [sha256.Size]byte
	mode           fs.FileMode
	uid, gid       uint32
	size, modified int64
	link           string
}
type footprint map[string]fileState

func (l *Layout) footprint(ctx context.Context) (footprint, error) {
	r, err := os.OpenRoot(l.workerRoot)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	ignore := map[string]bool{}
	for _, path := range strings.Fields("dev proc compat/linux/proc distfiles overlays packages portdistfiles usr/ports usr/src var/db/freebsd-update var/db/etcupdate var/db/ports var/db/pkg var/cache/pkg var/log var/run tmp var/tmp wrkdirs root/.ccache root/.pkg-cache .zfs") {
		ignore[path] = true
	}
	if l.Settings.CacheDir != "" {
		ignore[strings.TrimPrefix(cachePath(l.Settings), "/")] = true
	}
	files := footprint{}
	buf := make([]byte, 64<<10)
	err = fs.WalkDir(r.FS(), ".", func(path string, d fs.DirEntry, e error) error {
		if e != nil {
			return e
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		skip := ignore[path]
		for _, pattern := range l.Settings.Excludes {
			if match, _ := filepath.Match(strings.TrimPrefix(pattern, "."), "/"+path); match {
				skip = true
				break
			}
		}
		if skip {
			if d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		st, e := d.Info()
		if e != nil {
			return e
		}
		f := fileState{mode: st.Mode()}
		if sys, ok := st.Sys().(*syscall.Stat_t); ok {
			f.uid = sys.Uid
			f.gid = sys.Gid
		}
		if f.mode.IsRegular() {
			f.size = st.Size()
			f.modified = st.ModTime().UnixNano()
			src, e := r.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
			if e != nil {
				return e
			}
			h := sha256.New()
			_, e = io.CopyBuffer(h, struct{ io.Reader }{src}, buf)
			src.Close()
			if e != nil {
				return e
			}
			h.Sum(f.digest[:0])
		}
		if f.mode&os.ModeSymlink != 0 {
			f.link, e = r.Readlink(path)
			if e != nil {
				return e
			}
		}
		files[path] = f
		return nil
	})
	return files, err
}

func (before footprint) compare(after footprint, out io.Writer) error {
	return before.comparePhase(after, out, "deinstallation")
}
func (before footprint) comparePhase(after footprint, out io.Writer, phase string) error {
	var lines []string
	for path, info := range after {
		prev, found := before[path]
		if !found {
			lines = append(lines, "+ /"+path)
		} else if prev != info {
			lines = append(lines, "M /"+path)
		}
	}
	for path := range before {
		if _, found := after[path]; !found {
			lines = append(lines, "- /"+path)
		}
	}
	if len(lines) == 0 {
		return nil
	}
	slices.Sort(lines)
	if phase == "deinstallation" {
		fmt.Fprintln(out, "====> Checking for leftovers")
	} else {
		fmt.Fprintf(out, "====> Filesystem touched during %s:\n", phase)
	}
	for _, s := range lines {
		fmt.Fprintln(out, s)
	}
	return fmt.Errorf("%d filesystem changes after %s", len(lines), phase)
}
