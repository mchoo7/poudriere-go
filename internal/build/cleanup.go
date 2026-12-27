package build

import (
	"database/sql"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"poudriere/internal/storage"
)

// Status alone cannot distinguish a finished -NN or dry run from
// a normal completion when repairing the filesystem aliases.
const NoCommitMarker = ".poudriere.nocommit"

func CommitEnabled(parent *os.Root, name string) bool {
	_, err := parent.Lstat(filepath.Join(name, NoCommitMarker))
	return os.IsNotExist(err)
}

func cleanupName(key string) string { return fmt.Sprintf(".logclean-%x", key) }

func cleanupIdentity(info os.FileInfo) string {
	st := info.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d/%d", st.Dev, st.Ino)
}

func syncParent(parent *os.Root) error {
	dir, err := parent.Open(".")
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}

// A detached tree is deliberately absent from History, including when
// it was the last build for its master. Logclean must find it separately.
func (s *Store) PendingCleanup() ([]string, error) {
	names, err := s.masters()
	if err != nil {
		return nil, err
	}
	var pending []string
	for _, master := range names {
		if db := s.reader(master); db != nil {
			var found bool
			if err := db.QueryRow("SELECT EXISTS(SELECT 1 FROM builds WHERE deleting=1)").Scan(&found); err != nil {
				return nil, err
			}
			if found {
				pending = append(pending, master)
			}
		}
	}
	return pending, nil
}

// RemoveBuild runs under logclean's master lock. Atomically detach a native
// build before the first unlink, so readers never see a partially removed
// log tree. A copied log tree without matching state uses the legacy path.
func (s *Store) RemoveBuild(master, name string, remove func(string) error) error {
	root, actual, err := s.openBuild(master, name)
	if err != nil {
		return err
	}
	defer root.Close()
	key := token(root)
	if key == "" {
		return remove(actual)
	}
	if _, e := os.Lstat(filepath.Join(storage.Directory(s.root.Name()), master, "poudriere.db")); os.IsNotExist(e) {
		return remove(actual)
	} else if e != nil {
		return e
	}
	db, err := storage.Open(s.root.Name(), master, true)
	if err != nil {
		return err
	}
	defer db.Close()
	parent, err := dir(s.root, master)
	if err != nil {
		return err
	}
	defer parent.Close()
	info, err := root.Stat(".")
	if err != nil {
		return err
	}
	tmp := cleanupName(key)
	if _, e := parent.Lstat(tmp); !os.IsNotExist(e) {
		if e != nil {
			return e
		}
		return fmt.Errorf("log cleanup path already exists for %s", actual)
	}
	res, err := db.Exec("UPDATE builds SET deleting=1,cleanup_identity=? WHERE name=? AND token=?", cleanupIdentity(info), actual, key)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil {
		return err
	} else if n == 0 {
		return remove(actual)
	}
	rollback := func(cause error) error {
		_, e := db.Exec("UPDATE builds SET deleting=0,cleanup_identity='' WHERE name=? AND token=?", actual, key)
		return errors.Join(cause, e)
	}
	if err = parent.Rename(actual, tmp); err != nil {
		return rollback(err)
	}
	if err = syncParent(parent); err != nil {
		return err
	}
	stamp := directoryStamp(root)
	if err = remove(tmp); err != nil {
		// A refusal before deletion leaves the build available for retry.
		// A partial deletion stays hidden until recovery can finish it.
		if stamp != "" && stamp == directoryStamp(root) && token(root) == key {
			if e := parent.Rename(tmp, actual); e != nil {
				return errors.Join(err, e)
			}
			if e := syncParent(parent); e != nil {
				return errors.Join(err, e)
			}
			return rollback(err)
		}
		return err
	}
	return ReconcileCleanup(db, parent)
}

// ReconcileCleanup runs only while holding .build.lock. A crash during
// logclean may have left an entry hidden before or after directory removal.
func ReconcileCleanup(db *storage.DB, parent *os.Root) error {
	rows, err := db.Query("SELECT id,name,token,cleanup_identity FROM builds WHERE deleting=1")
	if err != nil {
		return err
	}
	defer rows.Close()
	var deleted, retained []int64
	removed := map[string]bool{}
	for rows.Next() {
		var name, key, identity string
		var id int64
		if err = rows.Scan(&id, &name, &key, &identity); err != nil {
			return err
		}
		if !Valid(name) {
			return os.ErrInvalid
		}
		if identity != "" {
			tmp := cleanupName(key)
			if st, e := parent.Lstat(tmp); e == nil {
				if !st.IsDir() || cleanupIdentity(st) != identity {
					return fmt.Errorf("unexpected directory during log cleanup for %s", name)
				}
				if err := parent.RemoveAll(tmp); err != nil {
					return err
				}
			} else if !os.IsNotExist(e) {
				return e
			}
		}
		if _, e := parent.Lstat(name); os.IsNotExist(e) {
			deleted = append(deleted, id)
			removed[name] = true
		} else if e != nil {
			return e
		} else {
			// A replacement directory with the same name must never inherit
			// the deleted build's results or log offsets.
			root, err := dir(parent, name)
			if err != nil {
				return err
			}
			marker, err := root.ReadFile(storage.Marker)
			root.Close()
			if err != nil && !os.IsNotExist(err) {
				return err
			}
			if strings.TrimSpace(string(marker)) == key {
				retained = append(retained, id)
			} else {
				deleted = append(deleted, id)
			}
		}
	}
	if err = rows.Err(); err != nil {
		return err
	}
	if len(deleted)+len(retained) == 0 {
		return nil
	}
	if err = repairRemovedLinks(parent, removed); err != nil {
		return err
	}
	if err = syncParent(parent); err != nil {
		return err
	}
	return db.Update(func(tx *sql.Tx) error {
		for _, id := range deleted {
			if _, err := tx.Exec("DELETE FROM builds WHERE deleting=1 AND id=?", id); err != nil {
				return err
			}
		}
		for _, id := range retained {
			if _, err := tx.Exec("UPDATE builds SET deleting=0,cleanup_identity='' WHERE id=?", id); err != nil {
				return err
			}
		}
		return nil
	})
}

// logclean normally fixes these links after removing all selected builds.
// A killed logclean may have removed the target before updating the links.
func repairRemovedLinks(parent *os.Root, removed map[string]bool) error {
	var list []Summary
	for _, aliasName := range []string{"latest", "latest-done"} {
		if !removed[resolve(parent, aliasName)] {
			continue
		}
		if list == nil {
			entries, err := fs.ReadDir(parent.FS(), ".")
			if err != nil {
				return err
			}
			list = []Summary{}
			for _, entry := range entries {
				name := entry.Name()
				if !entry.IsDir() || !Valid(name) || alias(name) {
					continue
				}
				r, err := dir(parent, name)
				if err != nil {
					continue
				}
				b, err := summary(r, filepath.Base(parent.Name()), name)
				r.Close()
				if err == nil {
					list = append(list, b)
				}
			}
			Sort(list)
		}
		target := AliasTarget(parent, aliasName, list)
		if target == "" {
			if err := parent.Remove(aliasName); err != nil {
				return err
			}
			continue
		}
		tmp := aliasName + ".tmp%"
		_ = parent.Remove(tmp)
		if err := parent.Symlink(target, tmp); err != nil {
			return err
		}
		if err := parent.Rename(tmp, aliasName); err != nil {
			return err
		}
	}
	return nil
}

// AliasTarget selects from newest-first history. Only latest can point
// to interrupted, dry-run or deliberately uncommitted builds.
func AliasTarget(parent *os.Root, aliasName string, history []Summary) string {
	for _, b := range history {
		if aliasName == "latest" || b.Completed() && CommitEnabled(parent, b.Name) {
			return b.Name
		}
	}
	return ""
}
