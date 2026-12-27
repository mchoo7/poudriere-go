package cli

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"
)

func treeMethod(f flags, fallback string) string {
	method := cmp.Or(f.get('m'), fallback)
	if strings.HasPrefix(method, "git") || strings.HasPrefix(method, "svn") {
		if f.has('U') {
			method = sourceMethod(method, f.get('U'))
		}
	}
	return method
}

func (a treeCommand) createTree(ctx context.Context, start time.Time, method string, meta map[string]string) (code int, failure error) {
	c, f, name := a.settings, a.flags, a.name
	jail := a.kind == "jail"
	kind := filepath.Base(a.base)
	mnt := f.get('M')

	if mnt == "" {
		mnt = filepath.Join(c.Base, kind, name)
	}
	mnt, err := filepath.Abs(mnt)
	if err != nil || mnt == "/" || strings.ContainsAny(mnt, "\r\n\t") {
		return 64, errors.New("invalid mountpoint")
	}
	meta["method"], meta["mnt"], meta["timestamp"], meta["created_fs"] = method, mnt, fmt.Sprint(start.Unix()), "0"
	if jail {
		if e := jailMetadata(f, method, meta); e != nil {
			return 1, e
		}
	}
	committed := false
	if method == "null" {
		mnt, err = filepath.EvalSymlinks(mnt)
		if err != nil || mnt == "/" {
			return 1, errors.New("invalid import directory")
		}
		meta["mnt"] = mnt
		if jail {
			if st, e := os.Stat(filepath.Join(mnt, "etc/login.conf")); e != nil || !st.Mode().IsRegular() {
				return 1, fmt.Errorf("%s must be populated by installworld (missing etc/login.conf)", mnt)
			}
		} else if st, e := os.Stat(mnt); e != nil || !st.IsDir() {
			return 1, errors.New("invalid ports tree")
		}
	} else {
		if jail && runtime.GOOS != "freebsd" {
			return 69, errors.New("jail creation requires FreeBSD")
		}
		if _, err = os.Lstat(mnt); !os.IsNotExist(err) {
			return 1, fmt.Errorf("destination already exists: %s", mnt)
		}
		dataset := f.get('f')
		if dataset == "" && c.Zpool != "" && !c.NoZFS {
			dataset = filepath.Join(c.Zpool, c.Zroot, kind, name)
		}
		if dataset != "" && dataset != "none" {
			for _, n := range strings.Split(dataset, "/") {
				if !validName(n) {
					return 64, errors.New("invalid dataset name")
				}
			}
			if !strings.Contains(dataset, "/") {
				return 64, errors.New("expected dataset below pool")
			}
			// -p also succeeds for an existing dataset. Use it only for
			// parents, so rollback can never destroy a preexisting dataset.
			if parent := filepath.Dir(dataset); strings.Contains(parent, "/") {
				if err = runTool(ctx, "/sbin/zfs", "create", "-p", parent); err != nil {
					return 1, err
				}
			}
			meta["fs"] = dataset
		}
		tree := managedTree{jail: jail}
		defer func() {
			if !committed && tree.dir != nil {
				if e := tree.remove(context.WithoutCancel(ctx)); e != nil {
					failure = errors.Join(failure, fmt.Errorf("cleaning up %s: %w", tree.path, e))
				}
			}
		}()
		if err = tree.create(ctx, mnt, meta["fs"]); err != nil {
			return 1, err
		}
		mnt = tree.path
		meta["mnt"] = mnt
		meta["created_fs"] = "1"
		meta["managed"] = mnt
		if !f.has('F') {
			if jail {
				err = a.installJail(ctx, method, mnt, meta)
			} else {
				err = checkout(ctx, c, f, method, f.get('B'), mnt, false)
			}
			if err != nil {
				return 1, err
			}
			if err = checkTree(mnt, jail); err != nil {
				return 1, err
			}
		}
	}
	if code, e := register(a.base, name, meta); e != nil {
		return code, e
	}
	committed = true
	if jail {
		message(start, "Jail %s %s %s is ready to be used", name, meta["version"], meta["arch"])
	} else {
		message(start, "Imported ports tree %q from %s", name, mnt)
	}
	return 0, nil
}
func checkTree(mnt string, jail bool) error {
	check := "Mk/bsd.port.mk"
	if jail {
		check = "usr/bin/make"
	}
	_, err := os.Stat(filepath.Join(mnt, check))
	return err
}
