package freebsd

import (
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
)

const preparing = ".poudriere-preparing"

func directoryID(st os.FileInfo) string {
	stat := st.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d/%d", stat.Dev, stat.Ino)
}

// Before installing an empty generation, bind its inode and nonce to the
// locked repository. Until the inventory is complete no workers use it.
func (r *Repository) createGeneration() error {
	db, err := r.database()
	if err != nil {
		return err
	}
	var random [16]byte
	if _, err = rand.Read(random[:]); err != nil {
		return err
	}
	token := fmt.Sprintf("%x", random)
	tmp := filepath.Join(r.root, ".preparing-"+token)
	if err = os.Mkdir(tmp, 0755); err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	f, err := os.OpenFile(filepath.Join(tmp, preparing), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(token)
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = syncDirectory(tmp); err != nil {
		return err
	}
	st, err := os.Lstat(tmp)
	if err != nil {
		return err
	}
	if _, err = db.Exec("INSERT OR REPLACE INTO repository_preparations VALUES(?,?,?,?)", r.repoID, r.generation, token, directoryID(st)); err != nil {
		return err
	}
	if err = os.Rename(tmp, r.dir); err != nil {
		return err
	}
	r.created = true
	return syncDirectory(r.root)
}

// A directory name alone never authorizes cleanup. Only an uncommitted
// preparation with both matching identities can be discarded and recopied.
func (r *Repository) restartPreparation() error {
	unknown := fmt.Errorf("repository generation %q exists and is not resumable", r.generation)
	st, err := os.Lstat(r.dir)
	if err != nil || !st.IsDir() {
		return unknown
	}
	marker := filepath.Join(r.dir, preparing)
	file, err := os.Lstat(marker)
	if err != nil || !file.Mode().IsRegular() || file.Size() != 32 {
		return unknown
	}
	data, err := os.ReadFile(marker)
	if err != nil {
		return err
	}
	db, err := r.database()
	if err != nil {
		return err
	}
	var found bool
	if err = db.QueryRow("SELECT EXISTS(SELECT 1 FROM repository_preparations WHERE repository=? AND name=? AND token=? AND identity=?)", r.repoID, r.generation, string(data), directoryID(st)).Scan(&found); err != nil {
		return err
	}
	if !found {
		return unknown
	}
	// Move it out of the generation namespace first so another interruption
	// during cleanup cannot leave a partly erased generation in the way.
	tmp, err := os.MkdirTemp(r.root, ".discard-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	if err = os.Rename(r.dir, filepath.Join(tmp, "incomplete")); err != nil {
		return err
	}
	return r.createGeneration()
}

func (r *Repository) finishPreparation() error {
	if err := os.Remove(filepath.Join(r.dir, preparing)); err != nil && !os.IsNotExist(err) {
		return err
	}
	db, err := r.database()
	if err != nil {
		return err
	}
	_, err = db.Exec("DELETE FROM repository_preparations WHERE repository=? AND name=?", r.repoID, r.generation)
	return err
}
