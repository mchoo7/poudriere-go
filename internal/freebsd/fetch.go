package freebsd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"poudriere/internal/engine"
)

// Give only the fetch phase a network stack. A fetcher sees a private
// distfile directory, a read-only package repository and no shared cache.
// A successful checksum is required before any new file is published.
func (p *Pool) fetch(ctx context.Context, id int, t engine.Task, out io.Writer) (func(), error) {
	noop := func() {}
	if p.layout == nil || len(t.Distfiles) == 0 {
		return noop, nil
	}
	l := *p.layout
	var cache *os.Root
	var err error
	if !l.NoCache {
		if cache, err = os.OpenRoot(l.Distfiles); err != nil {
			return noop, err
		}
		defer cache.Close()
	}
	var missing, cached []string
	for _, path := range t.Distfiles {
		if !filepath.IsLocal(path) || path != filepath.Clean(path) || strings.HasPrefix(path, ".") {
			return noop, fmt.Errorf("invalid distfile %q", path)
		}
		if cache != nil {
			if st, e := cache.Lstat(path); e == nil {
				if !st.Mode().IsRegular() {
					return noop, fmt.Errorf("invalid cached file %s", path)
				}
				cached = append(cached, path)
				continue
			} else if !os.IsNotExist(e) {
				return noop, e
			}
		}
		missing = append(missing, path)
	}
	if len(missing) == 0 {
		return noop, nil
	}
	stage, err := os.MkdirTemp(l.Work, "fetch-")
	if err != nil {
		return noop, err
	}
	cleanup := func() { os.RemoveAll(stage) }
	dir, err := os.OpenRoot(stage)
	if err != nil {
		return cleanup, err
	}
	defer dir.Close()
	for _, path := range cached {
		if err = copyDist(cache, dir, path); err != nil {
			return cleanup, err
		}
	}
	l.Distfiles = stage
	l.Query = true
	l.Network = true
	worker := *p
	worker.layout = &l
	err = worker.withJail(ctx, id, func(name string) error {
		if e := worker.bootstrap(ctx, name, out); e != nil {
			return e
		}
		return worker.phase(ctx, name, t.Origin, out, []string{"fetch", "checksum"})
	})
	if err != nil {
		return cleanup, err
	}
	if cache == nil {
		p.layout.Distfiles = stage
		return cleanup, nil
	}
	for _, path := range missing {
		if err = copyDist(dir, cache, path); err != nil {
			return cleanup, err
		}
	}
	return cleanup, nil
}

// Use an exclusive link to publish a fully copied file. Another builder
// sharing the cache may have fetched the same file in the meantime.
func copyDist(src, dst *os.Root, path string) error {
	if st, e := src.Lstat(path); e != nil || !st.Mode().IsRegular() {
		return errors.New("expected regular distfile")
	}
	file, err := src.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer file.Close()
	if st, e := file.Stat(); e != nil || !st.Mode().IsRegular() {
		return errors.New("expected regular distfile")
	}
	if err = dst.MkdirAll(filepath.Dir(path), 0755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dst.Name(), ".partial-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = io.Copy(tmp, file)
	err = errors.Join(err, tmp.Chmod(0644), tmp.Close())
	if err != nil {
		return err
	}
	if err = dst.Link(filepath.Base(tmp.Name()), path); os.IsExist(err) {
		return nil
	}
	return err
}
