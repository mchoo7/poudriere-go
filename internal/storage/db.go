// Package storage owns local, per-master SQLite databases. Only the
// coordinator and maintenance commands open writers or run migrations.
package storage

import (
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-sqlite3"
)

//go:embed migrations/*.sql
var migrations embed.FS

type DB struct {
	*sql.DB
	writer string
	closed sync.Once
}

type sharedWriter struct {
	db    *sql.DB
	ready chan struct{}
	err   error
	refs  int
}

var writers = make(map[string]*sharedWriter)
var writerMu sync.Mutex

// Repository, journal and maintenance handles share one writer per master.
// Opening or migrating another master need not wait for this one.
func (d *DB) Close() (err error) {
	d.closed.Do(func() {
		if d.writer != "" {
			writerMu.Lock()
			w := writers[d.writer]
			if w.refs > 1 {
				w.refs--
				writerMu.Unlock()
				return
			}
			// Keep the shared handle registered until the last checkpoint
			// finishes, without serializing writers on unrelated masters.
			writerMu.Unlock()
			_, _, err = d.Checkpoint()
			writerMu.Lock()
			w.refs--
			if w.refs != 0 {
				writerMu.Unlock()
				return
			}
			delete(writers, d.writer)
			writerMu.Unlock()
		}
		err = errors.Join(err, d.DB.Close())
	})
	return
}

// Checkpoint copies every WAL frame that is safe to checkpoint without
// waiting for readers. Remaining frames stay in the persistent WAL until
// the next automatic checkpoint or writer close.
func (d *DB) Checkpoint() (frames, copied int, err error) {
	if d.writer == "" {
		return 0, 0, fs.ErrPermission
	}
	var busy int
	err = d.QueryRow("PRAGMA wal_checkpoint(PASSIVE)").Scan(&busy, &frames, &copied)
	return
}

func Version(pkg string) string {
	if i := strings.LastIndexByte(pkg, '-'); i >= 0 {
		return pkg[i+1:]
	}
	return ""
}

const Marker = ".poudriere.dbid"
const applicationID = 0x504f5544

// Directory keeps state outside the log tree on normal installations.
// Standalone fixtures with no POUDRIERE_DATA use a hidden local directory.
func Directory(root string) string {
	root = filepath.Clean(root)
	if filepath.Base(root) == "bulk" && filepath.Base(filepath.Dir(root)) == "logs" {
		return filepath.Join(filepath.Dir(filepath.Dir(root)), "state")
	}
	return filepath.Join(root, ".state")
}

var driverOnce sync.Once

func Open(root, master string, write bool) (*DB, error) {
	if master == "" || strings.HasPrefix(master, ".") || strings.ContainsAny(master, "/\\\x00\n\r") {
		return nil, fs.ErrInvalid
	}
	base, err := filepath.Abs(Directory(root))
	if err != nil {
		return nil, err
	}
	dir := filepath.Join(base, master)
	for _, p := range []string{base, dir} {
		if write {
			if err = os.Mkdir(p, 0755); err != nil && !os.IsExist(err) {
				return nil, err
			}
		}
		info, e := os.Lstat(p)
		if e != nil {
			return nil, e
		}
		if !info.IsDir() {
			return nil, fmt.Errorf("invalid state directory %s", p)
		}
	}
	path := filepath.Join(dir, "poudriere.db")
	for _, suffix := range []string{"", "-wal", "-shm", "-journal"} {
		st, e := os.Lstat(path + suffix)
		if os.IsNotExist(e) && (write || suffix == "-journal") {
			continue
		}
		if e != nil {
			return nil, e
		}
		if !st.Mode().IsRegular() {
			return nil, fmt.Errorf("invalid database path %s", path+suffix)
		}
	}
	if !write {
		return connect(path, false)
	}
	writerMu.Lock()
	if w := writers[path]; w != nil {
		w.refs++
		writerMu.Unlock()
		<-w.ready
		if w.err != nil {
			return nil, w.err
		}
		return &DB{DB: w.db, writer: path}, nil
	}
	w := &sharedWriter{refs: 1, ready: make(chan struct{})}
	writers[path] = w
	writerMu.Unlock()
	db, err := connect(path, true)
	if err == nil {
		db.writer = path
		w.db = db.DB
	} else {
		w.err = err
		writerMu.Lock()
		delete(writers, path)
		writerMu.Unlock()
	}
	close(w.ready)
	return db, err
}

func connect(path string, write bool) (*DB, error) {
	driverOnce.Do(func() {
		sql.Register("poudriere-sqlite", &sqlite3.SQLiteDriver{ConnectHook: func(c *sqlite3.SQLiteConn) error {
			if _, err := c.Exec("PRAGMA trusted_schema=OFF", nil); err != nil {
				return err
			}
			if err := c.RegisterFunc("pkgversion", Version, true); err != nil {
				return err
			}
			if _, err := c.Exec("PRAGMA wal_autocheckpoint=1000", nil); err != nil {
				return err
			}
			return c.RegisterFunc("foldcase", strings.ToLower, true)
		}})
	})
	u := url.URL{Scheme: "file", Path: path}
	q := u.Query()
	q.Set("_busy_timeout", "5000")
	q.Set("_foreign_keys", "on")
	if write {
		q.Set("mode", "rwc")
		q.Set("_txlock", "immediate")
		q.Set("_synchronous", "FULL")
	} else {
		q.Set("mode", "ro")
		q.Set("_query_only", "on")
	}
	u.RawQuery = q.Encode()
	db, err := sql.Open("poudriere-sqlite", u.String())
	if err != nil {
		return nil, err
	}
	store := &DB{DB: db}
	if write {
		db.SetMaxOpenConns(1)
	} else {
		db.SetMaxOpenConns(4)
		db.SetConnMaxIdleTime(2 * time.Minute)
	}
	if err = store.initialize(write); err != nil {
		db.Close()
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	return store, nil
}

func (d *DB) initialize(write bool) error {
	var id, version int
	if err := d.QueryRow("PRAGMA application_id").Scan(&id); err != nil {
		return err
	}
	if err := d.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
		return err
	}
	files, err := fs.ReadDir(migrations, "migrations")
	if err != nil {
		return err
	}
	if id != applicationID && !(write && id == 0 && version == 0) {
		return errors.New("unexpected database identity")
	}
	if version > len(files) || version < 0 || !write && version != len(files) {
		return fmt.Errorf("unsupported database version %d", version)
	}
	if !write {
		return nil
	}
	if id == 0 {
		var count int
		if err = d.QueryRow("SELECT count(*) FROM sqlite_schema").Scan(&count); err != nil {
			return err
		}
		if count != 0 {
			return errors.New("refusing to migrate a foreign database")
		}
	}
	var mode string
	if err = d.QueryRow("PRAGMA journal_mode=WAL").Scan(&mode); err != nil {
		return err
	}
	if mode != "wal" {
		return errors.New("SQLite WAL unavailable")
	}
	// Keep sidecars after the last writer closes. The web account cannot
	// create them and immutable=1 would miss live transactions.
	conn, err := d.Conn(context.Background())
	if err != nil {
		return err
	}
	err = conn.Raw(func(v any) error {
		return v.(*sqlite3.SQLiteConn).SetFileControlInt("main", sqlite3.SQLITE_FCNTL_PERSIST_WAL, 1)
	})
	conn.Close()
	if err != nil {
		return err
	}
	if version == len(files) {
		return nil
	}
	return d.Update(func(tx *sql.Tx) error {
		if err := tx.QueryRow("PRAGMA user_version").Scan(&version); err != nil {
			return err
		}
		if version < 0 || version > len(files) {
			return errors.New("invalid schema version")
		}
		for _, f := range files[version:] {
			data, e := migrations.ReadFile("migrations/" + f.Name())
			if e != nil {
				return e
			}
			if _, e = tx.Exec(string(data)); e != nil {
				return fmt.Errorf("migrating %s: %w", f.Name(), e)
			}
		}
		_, err := tx.Exec(fmt.Sprintf("PRAGMA application_id=%d; PRAGMA user_version=%d", applicationID, len(files)))
		return err
	})
}

func (d *DB) Update(f func(*sql.Tx) error) error {
	tx, err := d.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if err = f(tx); err != nil {
		return err
	}
	return tx.Commit()
}
