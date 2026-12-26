package storage

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func fixture(t *testing.T) (string, *DB, Plan) {
	t.Helper()
	root := filepath.Join(t.TempDir(), "space ?# 雪", "logs", "bulk")
	if err := os.MkdirAll(root, 0755); err != nil {
		t.Fatal(err)
	}
	db, err := Open(root, "j-p", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	return root, db, Plan{Name: "one", Token: strings.Repeat("a", 32), Hash: "A", Workers: 2, Started: 100, Jobs: []Job{
		{Producer: "a", Package: "a", Origin: "cat/a", ToBuild: true, Outputs: []string{"a", "a-lib"}},
		{Producer: "b", Package: "b", Origin: "cat/b", ToBuild: true, BuildDeps: []string{"a"}},
	}}
}

func TestJournalTransactions(t *testing.T) {
	root, db, p := fixture(t)
	for pragma, want := range map[string]string{"journal_mode": "wal", "foreign_keys": "1", "synchronous": "2"} {
		var v string
		if err := db.QueryRow("PRAGMA " + pragma).Scan(&v); err != nil || v != want {
			t.Fatalf("%s %q %v", pragma, v, err)
		}
	}
	r, _, err := db.Start(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	ro, err := Open(root, "j-p", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, err = ro.Exec("DELETE FROM jobs"); err == nil {
		t.Fatal("read-only connection wrote")
	}
	if err = r.BeginJob("a", 1, "logs/a.log", 0, 101); err != nil {
		t.Fatal(err)
	}
	if err = r.Phase("a", "build", 10, 102); err != nil {
		t.Fatal(err)
	}
	o := Result{Producer: "a", Kind: "built", Available: true, Digests: map[string]string{"unknown": "sum"}}
	if err = r.Commit(o, 50); err == nil {
		t.Fatal("orphan output accepted")
	}
	var active string
	if err = ro.QueryRow("SELECT state FROM job_attempts").Scan(&active); err != nil || active != "running" {
		t.Fatal(active, err)
	}
	o.Digests = map[string]string{"a": "sum", "a-lib": "sum2"}
	if err = r.Commit(o, 50); err != nil {
		t.Fatal(err)
	}
	if err = r.Commit(o, 50); err == nil {
		t.Fatal("committed twice")
	}
	if err = r.BeginJob("b", 2, "logs/b.log", 0, 105); err != nil {
		t.Fatal(err)
	}
	if _, _, err = db.Recover("one", "wrong", false); err == nil {
		t.Fatal("missing identity")
	}
	status, _, err := db.Recover("one", p.Token, false)
	if err != nil || status != "stopped:crashed:" {
		t.Fatal(status, err)
	}
	sums, err := db.Archives(p)
	if err != nil || sums["a"]["a-lib"] != "sum2" {
		t.Fatal(sums, err)
	}
	r, saved, err := db.Start(p, nil)
	if err != nil || len(saved) != 1 {
		t.Fatal(saved, err)
	}
	if err = r.BeginJob("b", 1, "logs/b.log", 77, 200); err != nil {
		t.Fatal(err)
	}
	if err = r.Commit(Result{Producer: "b", Kind: "failed", Detail: "build failure"}, 98); err != nil {
		t.Fatal(err)
	}
	if err = r.Transition("completed", "stopped:done:", 300); err != nil {
		t.Fatal(err)
	}
	for q, want := range map[string]int{
		"SELECT count(*) FROM build_runs":                             2,
		"SELECT count(*) FROM job_attempts":                           3,
		"SELECT count(*) FROM job_dependencies":                       1,
		"SELECT count(*) FROM logs WHERE end_offset=77":               1,
		"SELECT count(*) FROM job_phases WHERE end_offset=77":         1,
		"SELECT count(*) FROM job_attempts WHERE state='interrupted'": 1,
		"SELECT n FROM build_stats WHERE kind='built'":                1,
		"SELECT n FROM build_stats WHERE kind='failed'":               1,
	} {
		var n int
		if e := ro.QueryRow(q).Scan(&n); e != nil || n != want {
			t.Fatal(q, n, e)
		}
	}
	p.Hash = "B"
	if _, _, err = db.Start(p, nil); err == nil {
		t.Fatal("plan mismatch accepted")
	}
}

func TestMigrations(t *testing.T) {
	root, db, _ := fixture(t)
	if _, err := db.Exec("PRAGMA user_version=999"); err != nil {
		t.Fatal(err)
	}
	db.Close()
	for _, write := range []bool{true, false} {
		if d, e := Open(root, "j-p", write); e == nil {
			d.Close()
			t.Fatal("unknown schema accepted")
		}
	}
	if d, e := Open(root, "../escape", true); e == nil {
		d.Close()
		t.Fatal("escaped")
	}
	for _, name := range []string{"database", "directory"} {
		dir := filepath.Join(Directory(root), name)
		if name == "database" {
			if err := os.Mkdir(dir, 0755); err != nil {
				t.Fatal(err)
			}
			dir = filepath.Join(dir, "poudriere.db")
		}
		if err := os.Symlink(filepath.Join(Directory(root), "j-p"), dir); err != nil {
			t.Fatal(err)
		}
		if d, e := Open(root, name, true); e == nil {
			d.Close()
			t.Fatal("followed symlink")
		}
	}
	if _, e := Open(root, "missing", false); !os.IsNotExist(e) {
		t.Fatal(e)
	}
}

func TestAtomicInvalidImport(t *testing.T) {
	_, db, p := fixture(t)
	if _, _, err := db.Start(p, []Result{{Producer: "b", Kind: "skipped", Detail: "absent"}}); err == nil {
		t.Fatal("bad blocker")
	}
	var id int64
	if e := db.QueryRow("SELECT id FROM builds").Scan(&id); e != sql.ErrNoRows {
		t.Fatal(e)
	}
}

func oldDatabase(t *testing.T, root string) {
	t.Helper()
	dir := filepath.Join(Directory(root), "j-p")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite3", filepath.Join(dir, "poudriere.db"))
	if err != nil {
		t.Fatal(err)
	}
	first, err := migrations.ReadFile("migrations/001_initial.sql")
	if err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec(string(first) + fmt.Sprintf(`PRAGMA application_id=%d; PRAGMA user_version=1;
 INSERT INTO builds VALUES (1,'old','token','j','p','','','','','a',1,2,'completed','stopped:done:',0,0,0);
 INSERT INTO jobs(build_id,producer,origin,flavor,subpackage,pkgname,priority,inputs,reason,ordinal,search)
 VALUES (1,'a','cat/a','','','a',0,'','',1,''),(1,'b','cat/b','','','b',0,'','',2,'');`, applicationID)); err != nil {
		t.Fatal(err)
	}
	db.Close()
}

func TestUpgradeAndReadOnlyOpen(t *testing.T) {
	root := t.TempDir()
	oldDatabase(t, root)
	if reader, err := Open(root, "j-p", false); err == nil {
		reader.Close()
		t.Fatal("reader migrated the schema")
	}
	upgraded, err := Open(root, "j-p", true)
	if err != nil {
		t.Fatal(err)
	}
	defer upgraded.Close()
	var n int
	if err = upgraded.QueryRow("SELECT count(*) FROM jobs LEFT JOIN packages ON packages.pkgname=jobs.pkgname").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	upgraded.Close()
	wal := filepath.Join(Directory(root), "j-p", "poudriere.db-wal")
	if err = os.Rename(wal, wal+".saved"); err != nil {
		t.Fatal(err)
	}
	if reader, err := Open(root, "j-p", false); err == nil {
		reader.Close()
		t.Fatal("reader opened without sidecars")
	}
	if _, err = os.Lstat(wal); !os.IsNotExist(err) {
		t.Fatal("reader created a sidecar", err)
	}
}

func TestUpgradeReportHistory(t *testing.T) {
	root := t.TempDir()
	oldDatabase(t, root)
	old, err := sql.Open("sqlite3", filepath.Join(Directory(root), "j-p", "poudriere.db"))
	if err != nil {
		t.Fatal(err)
	}
	_, err = old.Exec(`
 UPDATE jobs SET result='failed',detail='build compiler' WHERE producer='a';
 INSERT INTO build_stats VALUES(1,'queued',2),(1,'tobuild',1);
 INSERT INTO job_outputs SELECT id,'a-lib-1','sum' FROM jobs WHERE producer='a';`)
	old.Close()
	if err != nil {
		t.Fatal(err)
	}
	db, err := Open(root, "j-p", true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var version, digest string
	if err = db.QueryRow(`SELECT r.version,a.digest FROM resolved_archives r JOIN artifacts a ON a.id=r.artifact_id
 WHERE r.producer='a' AND r.pkgname='a-lib-1'`).Scan(&version, &digest); err != nil || version != "1" || digest != "sum" {
		t.Fatal(version, digest, err)
	}
	var known int
	if err = db.QueryRow("SELECT count(to_build) FROM jobs").Scan(&known); err != nil || known != 0 {
		t.Fatal("inferred ambiguous queue membership", known, err)
	}
	for _, retained := range []int{1, 0} {
		if retained == 0 {
			if _, err = db.Exec("UPDATE builds SET deleting=1; DELETE FROM builds"); err != nil {
				t.Fatal(err)
			}
		}
		var phase, class, reason string
		if err = db.QueryRow("SELECT failure_phase,failure_class,failure_reason FROM port_history WHERE result='failed' AND retained=?", retained).Scan(&phase, &class, &reason); err != nil || phase != "build" || class != "compiler" || reason != "" {
			t.Fatal(retained, phase, class, reason, err)
		}
	}
}

func TestRejectForeignDatabase(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(Directory(root), "foreign")
	if err := os.MkdirAll(dir, 0755); err != nil {
		t.Fatal(err)
	}
	other, err := sql.Open("sqlite3", filepath.Join(dir, "poudriere.db"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = other.Exec("CREATE TABLE other (data TEXT)"); err != nil {
		t.Fatal(err)
	}
	other.Close()
	if db, err := Open(root, "foreign", true); err == nil {
		db.Close()
		t.Fatal("accepted another application's database")
	}
}

func TestCrashExcludesDowntime(t *testing.T) {
	_, db, p := fixture(t)
	run, _, err := db.Start(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err = run.BeginJob("a", 1, "logs/a.log", 0, 1); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE build_runs SET started_at=100; UPDATE job_attempts SET started_at=110; UPDATE job_phases SET started_at=110; UPDATE build_events SET at=120"); err != nil {
		t.Fatal(err)
	}
	if _, ended, err := db.Recover(p.Name, p.Token, false); err != nil || ended != 120 {
		t.Fatal(ended, err)
	}
	for _, table := range []string{"job_phases", "job_attempts", "build_runs"} {
		var end int
		if err = db.QueryRow("SELECT ended_at FROM " + table).Scan(&end); err != nil || end != 120 {
			t.Fatal(table, end, err)
		}
	}
}

func TestWriterSharingAndRetention(t *testing.T) {
	root, db, p := fixture(t)
	second, err := Open(root, "j-p", true)
	if err != nil {
		t.Fatal(err)
	}
	defer second.Close()
	if db.DB != second.DB || db.Stats().MaxOpenConnections != 1 {
		t.Fatal("writers use different connections")
	}
	if err = db.Close(); err != nil {
		t.Fatal(err)
	}
	r, _, err := second.Start(p, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = second.Exec(`WITH RECURSIVE numbers(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n<8446)
 INSERT INTO build_events(build_id,kind,at) SELECT ?,'fixture',n FROM numbers`, r.BuildID); err != nil {
		t.Fatal(err)
	}
	if _, err = second.Exec(`WITH RECURSIVE numbers(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM numbers WHERE n<3600)
 INSERT INTO resource_samples(build_id,at,clock,elapsed,loadavg,swap) SELECT ?,n,n,n,'','' FROM numbers`, r.BuildID); err != nil {
		t.Fatal(err)
	}
	if err = r.Sample("load", "swap", 3601, 3601, 8192); err != nil {
		t.Fatal(err)
	}
	reader, err := Open(root, "j-p", false)
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if reader.Stats().MaxOpenConnections != 4 {
		t.Fatal(reader.Stats())
	}
	for q, want := range map[string]int{
		"SELECT count(*) FROM build_events":                                  8192,
		"SELECT count(*) FROM resource_samples":                              3600,
		"SELECT memory_bytes FROM resource_samples ORDER BY id DESC LIMIT 1": 8192,
	} {
		var n int
		if err = reader.QueryRow(q).Scan(&n); err != nil || n != want {
			t.Fatal(q, n, err)
		}
	}
}

func TestCheckpointWithSnapshot(t *testing.T) {
	root, db, p := fixture(t)
	if _, _, err := db.Start(p, nil); err != nil {
		t.Fatal(err)
	}
	ro, err := Open(root, "j-p", false)
	if err != nil {
		t.Fatal(err)
	}
	defer ro.Close()
	if _, _, err := ro.Checkpoint(); err == nil {
		t.Fatal("reader checkpointed WAL")
	}
	tx, err := ro.Begin()
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	var state string
	if err := tx.QueryRow("SELECT state FROM builds").Scan(&state); err != nil {
		t.Fatal(err)
	}
	if _, err = db.Exec("UPDATE builds SET state='running'"); err != nil {
		t.Fatal(err)
	}
	if frames, copied, err := db.Checkpoint(); err != nil || copied >= frames {
		t.Fatal(frames, copied, err)
	}
	var old string
	if err := tx.QueryRow("SELECT state FROM builds").Scan(&old); err != nil || old != state {
		t.Fatal(old, err)
	}
	if err := tx.Rollback(); err != nil {
		t.Fatal(err)
	}
	if frames, copied, err := db.Checkpoint(); err != nil || copied != frames || frames < 1 {
		t.Fatal(frames, copied, err)
	}
}

func TestUpgradeGenerationPackages(t *testing.T) {
	root := t.TempDir()
	oldDatabase(t, root)
	bootstrap, err := Open(root, "bootstrap", true)
	if err != nil {
		t.Fatal(err)
	}
	bootstrap.Close()
	old, err := sql.Open("poudriere-sqlite", filepath.Join(Directory(root), "j-p", "poudriere.db"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"002_repository.sql", "003_recovery.sql", "004_reports.sql", "005_plan_metadata.sql"} {
		migration, err := migrations.ReadFile("migrations/" + name)
		if err != nil {
			t.Fatal(err)
		}
		if _, err = old.Exec(string(migration)); err != nil {
			t.Fatal(err)
		}
	}
	_, err = old.Exec(`PRAGMA user_version=5;
INSERT INTO repository_generations(id,token,repository,name,flat,state,build_token) VALUES (2,'gen','repo','old',0,'published','token');
INSERT INTO artifacts VALUES (3,'a','sum','1',220);
INSERT INTO artifacts VALUES (5,'expired','unused','1',100);
INSERT INTO packages VALUES (4,2,'a','cat/a','ABI','','sum','inputs',0,1,'{}',3);
INSERT INTO package_dependencies VALUES(4,'run',0,'b');
INSERT INTO package_options VALUES(4,0,'DOCS=on');
INSERT INTO package_libraries VALUES(4,'requires',0,'libb.so');
INSERT INTO job_outputs SELECT id,'a','sum',3,1 FROM jobs WHERE producer='a';`)
	old.Close()
	if err != nil {
		t.Fatal(err)
	}
	db, err := Open(root, "j-p", true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err = db.QueryRow("SELECT count(*) FROM artifacts").Scan(&n); err != nil || n != 1 {
		t.Fatal("migration should keep only referenced artifacts", n, err)
	}
	if err = db.QueryRow(`SELECT count(*) FROM job_outputs o JOIN generation_packages g USING(package_id)
 JOIN package_dependencies d USING(package_id) JOIN package_options v USING(package_id)
 JOIN package_libraries l USING(package_id) WHERE o.package_id=4 AND g.generation_id=2
 AND d.dependency='b' AND v.value='DOCS=on' AND l.name='libb.so'`).Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err = db.Exec("DELETE FROM repository_generations"); err != nil {
		t.Fatal(err)
	}
	if err = db.QueryRow("SELECT count(*) FROM packages").Scan(&n); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if _, err = db.Exec("DELETE FROM builds"); err != nil {
		t.Fatal(err)
	}
	for _, q := range []string{"SELECT count(*) FROM packages", "SELECT count(*) FROM artifacts", "SELECT count(*) FROM pragma_foreign_key_check"} {
		if err = db.QueryRow(q).Scan(&n); err != nil || n != 0 {
			t.Fatal(q, n, err)
		}
	}
}

func TestUpgradeBuildPolicy(t *testing.T) {
	_, db, p := fixture(t)
	if _, _, err := db.Start(p, nil); err != nil {
		t.Fatal(err)
	}
	p.Existing, p.Policy = true, "current"
	if _, _, err := db.Start(p, nil); err != nil {
		t.Fatal(err)
	}
	p.Policy = "changed"
	if _, _, err := db.Start(p, nil); err == nil || !strings.Contains(err.Error(), "policy differs") {
		t.Fatal(err)
	}
	var n int
	if err := db.QueryRow("SELECT count(*) FROM build_runs").Scan(&n); err != nil || n != 2 {
		t.Fatal(n, err)
	}
}
