package storage

import (
	"database/sql"
	"path/filepath"
	"testing"

	"github.com/mattn/go-sqlite3"
	"poudriere/internal/testutil"
)

// Writers use one connection. Install a SQLite callback so we lose the
// process during the actual write transaction, before COMMIT or defers.
func killOnWrite(t *testing.T, d *DB, table string, kill func()) {
	t.Helper()
	conn, err := d.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if err = conn.Raw(func(v any) error {
		v.(*sqlite3.SQLiteConn).RegisterUpdateHook(func(_ int, _, name string, _ int64) {
			if name == table {
				kill()
			}
		})
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

func TestKillMigration(t *testing.T) {
	root := testutil.Crash(t, func(root string, kill func()) {
		oldDatabase(t, root)
		// Register the normal connection hooks, then open the old DB before initialize.
		other, err := Open(root, "bootstrap", true)
		if err != nil {
			t.Fatal(err)
		}
		other.Close()
		db, err := sql.Open("poudriere-sqlite", filepath.Join(Directory(root), "j-p", "poudriere.db"))
		if err != nil {
			t.Fatal(err)
		}
		db.SetMaxOpenConns(1)
		d := &DB{DB: db}
		killOnWrite(t, d, "jobs", kill)
		if err = d.initialize(true); err != nil {
			t.Fatal(err)
		}
	})
	db, err := sql.Open("sqlite3", filepath.Join(Directory(root), "j-p", "poudriere.db"))
	if err != nil {
		t.Fatal(err)
	}
	var n int
	if err = db.QueryRow("PRAGMA user_version").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if err = db.QueryRow("SELECT count(*) FROM sqlite_schema WHERE name='packages'").Scan(&n); err != nil || n != 0 {
		t.Fatal(n, err)
	}
	db.Close()
	upgraded, err := Open(root, "j-p", true)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	if err = upgraded.QueryRow("SELECT count(*) FROM plan_ports").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}

func TestKillJobCommit(t *testing.T) {
	p := Plan{Name: "build", Token: "token", Workers: 1, Jobs: []Job{{Producer: "a", Origin: "cat/a", Package: "a", Outputs: []string{"a", "docs"}}}}
	root := testutil.Crash(t, func(root string, kill func()) {
		db, err := Open(root, "j-p", true)
		if err != nil {
			t.Fatal(err)
		}
		run, _, err := db.Start(p, nil)
		if err != nil {
			t.Fatal(err)
		}
		if err = run.BeginJob("a", 1, "logs/a.log", 0, 1); err != nil {
			t.Fatal(err)
		}
		killOnWrite(t, db, "build_events", kill)
		if err = run.Commit(Result{Producer: "a", Kind: "built", Available: true, Digests: map[string]string{"a": "sum", "docs": "sum2"}, Packages: map[string]Package{"a": {Attributes: []byte("{}"), Options: []string{"DOCS=on"}}, "docs": {Attributes: []byte("{}")}}}, 20); err != nil {
			t.Fatal(err)
		}
	})
	db, err := Open(root, "j-p", true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range []string{"SELECT count(*) FROM packages", "SELECT count(*) FROM package_options", "SELECT count(*) FROM artifacts", "SELECT count(*) FROM job_outputs WHERE available=1", "SELECT count(*) FROM job_attempts WHERE ended_at IS NOT NULL", "SELECT count(*) FROM build_stats WHERE kind='built' AND n>0"} {
		var n int
		if err = db.QueryRow(q).Scan(&n); err != nil || n != 0 {
			t.Fatal(q, n, err)
		}
	}
	if _, _, err = db.Recover(p.Name, p.Token, false); err != nil {
		t.Fatal(err)
	}
	run, saved, err := db.Start(p, nil)
	if err != nil || len(saved) > 0 {
		t.Fatal(saved, err)
	}
	names, err := run.InterruptedOutputs()
	if err != nil || len(names["a"]) != 2 {
		t.Fatal(names, err)
	}
}
