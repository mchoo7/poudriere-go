package build

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"poudriere/internal/storage"
)

func TestIndexedHistoryRevision(t *testing.T) {
	root := t.TempDir()
	const master = "j-t"
	base := filepath.Join(root, master)
	db, err := storage.Open(root, master, true)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var runs []*storage.Run
	for i, name := range []string{"one", "two"} {
		key := strings.Repeat(string(rune('a'+i)), 32)
		put(t, filepath.Join(base, name), storage.Marker, key)
		r, _, err := db.Start(storage.Plan{Name: name, Token: key, Started: int64(100 + i), Workers: 1}, nil)
		if err != nil {
			t.Fatal(err)
		}
		runs = append(runs, r)
	}
	link(t, filepath.Join(base, "latest"), "two")
	dir, err := os.OpenRoot(base)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if err = RecordHistory(db, dir); err != nil {
		t.Fatal(err)
	}
	if err := PublishMaster(base, db); err != nil {
		t.Fatal(err)
	}
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	if h, ok := s.HistoryPage(master, "", "", "", 1, 1); !ok || h.Total != 2 || h.Builds[0].Name != "two" {
		t.Fatal(h, ok)
	}
	if h, err := s.History(master); err != nil || len(h) != 2 || len(s.coverage) != 0 {
		t.Fatal("unexpected filesystem reconciliation", h, err)
	}
	revision := func() [2]uint64 {
		t.Helper()
		var rev [2]uint64
		for i, m := range []string{master, ""} {
			v, err := s.Revision(m, "")
			if err != nil {
				t.Fatal(err)
			}
			rev[i] = v
		}
		return rev
	}
	before := revision()
	put(t, base, ".data.json", "stale export")
	if now := revision(); now != before {
		t.Fatal("watched exported files", before, now)
	}
	if err := runs[0].Transition("running", "parallel_build:", 0); err != nil {
		t.Fatal(err)
	}
	after := revision()
	if before[0] == after[0] || before[1] == after[1] {
		t.Fatal("missed non-latest event", before, after)
	}
	if _, err = db.Exec("UPDATE builds SET deleting=1 WHERE name='one'"); err != nil {
		t.Fatal(err)
	}
	if now := revision(); now[0] == after[0] || now[1] == after[1] {
		t.Fatal("missed logclean", after, now)
	}
	if _, err = db.Exec("UPDATE builds SET deleting=0"); err != nil {
		t.Fatal(err)
	}
	put(t, filepath.Join(base, "legacy"), ".poudriere.buildname", "legacy")
	if _, ok := s.HistoryPage(master, "", "", "", 1, 25); ok {
		t.Fatal("ignored new legacy logs")
	}
	if h, err := s.History(master); err != nil || len(h) != 3 {
		t.Fatal(h, err)
	}
}

func TestTrendPaginationAndArchitecture(t *testing.T) {
	root := t.TempDir()
	for _, arch := range []string{"amd64", "arm64"} {
		m := arch + "-default"
		if err := os.Mkdir(filepath.Join(root, m), 0755); err != nil {
			t.Fatal(err)
		}
		db, err := storage.Open(root, m, true)
		if err != nil {
			t.Fatal(err)
		}
		// Include retained statistics without logs, one failure on both
		// architectures and one confined to arm64.
		for i, name := range []string{"first", "last"} {
			if _, err := db.Exec("INSERT INTO historical_builds VALUES(?,?,?,?,?,'completed',0,1)", name, name, arch, i+1, i+2); err != nil {
				t.Fatal(err)
			}
			for _, origin := range []string{"devel/alpha", "devel/beta", "devel/gamma", "devel/other"} {
				outcome, reason := "built", ""
				if origin == "devel/alpha" || origin == "devel/beta" && arch == "arm64" && i == 1 {
					outcome, reason = "failed", "compiler error"
				}
				if _, err := db.Exec("INSERT INTO historical_jobs VALUES(?,?, '', '', ?, ?, ?, '', '', ?)", name, origin, origin, outcome, 100+25*i, reason); err != nil {
					t.Fatal(err)
				}
			}
		}
		if err := db.Close(); err != nil {
			t.Fatal(err)
		}
	}
	s := store(t, root)
	for _, tc := range []struct {
		master, filter, arch string
		page, size, total    int
		want                 string
	}{
		{"arm64-default", "", "", 2, 2, 4, "devel/gamma devel/other"},
		{"arm64-default", "", "", 999, 3, 4, "devel/other"},
		{"arm64-default", "failed", "arm64", 1, 1, 1, "devel/beta"},
		{"", "new", "arm64", 1, 1, 1, "devel/beta"},
		{"", "failed", "amd64", 1, 1, 0, ""},
		{"", "", "", 2, 2, 8, "devel/beta devel/beta"},
		{"", "failed", "", 7, 2, 3, "devel/beta"},
		{"", "slower", "", 2, 2, 5, "devel/other devel/gamma"},
	} {
		rows, total, err := s.TrendPage(tc.master, "DEVEL", tc.filter, tc.arch, tc.page, tc.size)
		var origins []string
		for _, r := range rows {
			if r.CurrentFile != "" || r.PreviousFile != "" || r.Latest != "last" || r.Previous != "first" || r.Origin == "devel/alpha" && r.PriorFailure != "compiler error" {
				t.Fatalf("unexpected history %+v", r)
			}
			origins = append(origins, r.Origin)
		}
		if err != nil || total != tc.total || strings.Join(origins, " ") != tc.want {
			t.Errorf("%+v: got %v of %d, %v", tc, origins, total, err)
		}
	}
}

// Both paths rank the same two compilations per port. Compare the cost
// of transferring every comparison to Go with reading one dashboard page.
func BenchmarkTrendPage(b *testing.B) {
	root := b.TempDir()
	const master = "j-default"
	if err := os.Mkdir(filepath.Join(root, master), 0755); err != nil {
		b.Fatal(err)
	}
	db, err := storage.Open(root, master, true)
	if err != nil {
		b.Fatal(err)
	}
	defer db.Close()
	_, err = db.Exec(`INSERT INTO historical_builds VALUES
 ('a','old','amd64',1,2,'completed',0,1),('b','new','amd64',3,4,'completed',0,1);
 WITH RECURSIVE ports(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM ports WHERE n<30000)
 INSERT INTO historical_jobs
 SELECT token,'category/port'||n,'','','port'||n||'-1',
 CASE WHEN token='b' AND n%100=0 THEN 'failed' ELSE 'built' END,10,'','',''
 FROM historical_builds CROSS JOIN ports;`)
	if err != nil {
		b.Fatal(err)
	}
	s, err := Open(root)
	if err != nil {
		b.Fatal(err)
	}
	defer s.Close()
	for name, size := range map[string]int{"Full": 30000, "Page": 25} {
		b.Run(name, func(b *testing.B) {
			for range b.N {
				rows, total, err := s.TrendPage(master, "", "", "", 1, size)
				if err != nil || total != 30000 || len(rows) != size || rows[0].Failures != 1 || rows[0].Runs != 2 {
					b.Fatal(total, len(rows), err)
				}
			}
		})
	}
}
