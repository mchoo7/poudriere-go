package build

import (
	"cmp"
	"database/sql"
	"fmt"
	"io/fs"
	"os"
	"slices"
	"strings"
	"sync"
	"syscall"

	"poudriere/internal/storage"
)

type HistoryWindow struct {
	Builds                                   []Summary
	Total, Running, Failed, Completed, Ports int
}

// A copied tree or a directory changed by another implementation must
// be reconciled before its history can be answered entirely from SQLite.
func directoryStamp(r *os.Root) string {
	st, err := r.Stat(".")
	if err != nil {
		return ""
	}
	info := st.Sys().(*syscall.Stat_t)
	return fmt.Sprintf("%d/%d/%d/%d/%d", info.Dev, info.Ino, info.Nlink, st.Size(), st.ModTime().UnixNano())
}

func verifyHistory(r *os.Root, db summaryReader, stamp string) bool {
	if stamp == "" {
		return false
	}
	entries, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		return false
	}
	n := 0
	for _, e := range entries {
		if e.IsDir() && Valid(e.Name()) && !alias(e.Name()) {
			n++
		}
	}
	rows, err := db.Query("SELECT name,token FROM builds WHERE deleting=0")
	if err != nil {
		return false
	}
	defer rows.Close()
	for rows.Next() {
		var name, key string
		if rows.Scan(&name, &key) != nil || !matchToken(r, name, key) {
			return false
		}
		n--
	}
	return rows.Err() == nil && n == 0 && stamp == directoryStamp(r)
}

// RecordHistory is called by a writer under the master lock, after the
// directory and compatibility indexes have settled. Failure to certify
// a mixed installation is normal. Readers can still use the old files.
func RecordHistory(db *storage.DB, r *os.Root) error {
	stamp := directoryStamp(r)
	var prev string
	if err := db.QueryRow("SELECT directory FROM history_state").Scan(&prev); err != nil {
		return err
	}
	if stamp == prev {
		return nil
	}
	if !verifyHistory(r, db, stamp) {
		stamp = ""
	}
	_, err := db.Exec("UPDATE history_state SET directory=?", stamp)
	return err
}

func (s *Store) covered(m string, r *os.Root, tx *sql.Tx) bool {
	stamp := directoryStamp(r)
	var recorded string
	if stamp == "" || tx.QueryRow("SELECT directory FROM history_state").Scan(&recorded) != nil {
		return false
	}
	if recorded == stamp {
		return true
	}
	// A read-only log copy may have a different device or inode. Check it
	// at most once per directory change, including negative results.
	s.mu.Lock()
	prev := s.coverage[m]
	s.mu.Unlock()
	if prev.stamp == stamp {
		return prev.ok
	}
	ok := verifyHistory(r, tx, stamp)
	s.mu.Lock()
	if s.coverage == nil {
		s.coverage = make(map[string]coverage)
	}
	s.coverage[m] = coverage{stamp, ok}
	s.mu.Unlock()
	return ok
}

type coverage struct {
	stamp string
	ok    bool
}

func (s *Store) indexedHistory(r *os.Root, master string) ([]Summary, bool) {
	db := s.reader(master)
	if db == nil {
		return nil, false
	}
	tx, err := db.Begin()
	if err != nil {
		return nil, false
	}
	defer tx.Rollback()
	if !s.covered(master, r, tx) {
		return nil, false
	}
	index := summaries(tx, master, "")
	if index == nil {
		return nil, false
	}
	list := make([]Summary, 0, len(index))
	for _, item := range index {
		list = append(list, item.Summary)
	}
	Sort(list)
	return list, true
}

func matchToken(r *os.Root, name, t string) bool {
	b, e := dir(r, name)
	if e != nil {
		return false
	}
	defer b.Close()
	return t != "" && token(b) == t
}

func (s *Store) masters() ([]string, error) {
	stamp := directoryStamp(s.root)
	s.mu.Lock()
	if stamp != "" && stamp == s.masterStamp {
		names := s.masterNames
		s.mu.Unlock()
		return names, nil
	}
	s.mu.Unlock()
	entries, e := fs.ReadDir(s.root.FS(), ".")
	if e != nil {
		return nil, e
	}
	var names []string
	for _, f := range entries {
		if f.IsDir() && Valid(f.Name()) {
			names = append(names, f.Name())
		}
	}
	s.mu.Lock()
	s.masterStamp, s.masterNames = stamp, names
	s.mu.Unlock()
	return names, nil
}

func parallelMasters(names []string, visit func(int, string)) {
	var wg sync.WaitGroup
	n := min(len(names), 8)
	for k := range n {
		wg.Go(func() {
			for i := k; i < len(names); i += n {
				visit(i, names[i])
			}
		})
	}
	wg.Wait()
}

const historyView = `WITH history AS (
 SELECT b.*, f.n AS failed,t.n AS built,
 CASE WHEN b.status NOT LIKE 'stopped:%' AND b.status NOT IN ('done','crashed','sigterm','sigint','stop','stopped','') THEN 'Running'
 WHEN f.n>0 OR instr(b.status,'crashed')>0 THEN 'Failed'
 WHEN instr(b.status,'done')>0 THEN 'Completed' ELSE 'Stopped' END AS label
 FROM builds b JOIN build_stats f ON f.build_id=b.id AND f.kind='failed'
 JOIN build_stats t ON t.build_id=b.id AND t.kind='built' WHERE b.deleting=0) `

func (s *Store) historyWindow(master, filter, q, order string, page, size int, prefix bool) (HistoryWindow, bool) {
	var out HistoryWindow
	r, err := dir(s.root, master)
	if err != nil {
		return out, false
	}
	defer r.Close()
	db := s.reader(master)
	if db == nil {
		return out, false
	}
	tx, err := db.Begin()
	if err != nil {
		return out, false
	}
	defer tx.Rollback()
	if !s.covered(master, r, tx) {
		return out, false
	}
	where := " WHERE 1"
	var args []any
	if filter != "" {
		where += " AND label=? COLLATE NOCASE"
		args = append(args, filter)
	}
	if q = strings.ToLower(strings.TrimSpace(q)); q != "" && !strings.Contains(strings.ToLower(master), q) {
		where += " AND instr(foldcase(name||char(31)||jail||char(31)||tree||char(31)||set_name||char(31)||git_hash),?)"
		args = append(args, q)
	}
	if tx.QueryRow(historyView+`SELECT count(*) FILTER (`+where+`),count(*) FILTER (WHERE label='Running'),
 count(*) FILTER (WHERE label='Failed'),count(*) FILTER (WHERE label='Completed'),coalesce(sum(built),0) FROM history`, args...).Scan(&out.Total, &out.Running, &out.Failed, &out.Completed, &out.Ports) != nil {
		return out, false
	}
	key := map[string]string{"status": "label", "name": "name", "started": "started_at", "failed": "failed"}[strings.TrimPrefix(order, "-")]
	if key != "" {
		if strings.HasPrefix(order, "-") {
			key += " DESC"
		}
		key += ","
	}
	start := (min(max(page, 1), max(1, (out.Total+size-1)/size)) - 1) * size
	if prefix {
		size += start
		start = 0
	}
	rows, err := tx.Query(historyView+"SELECT name FROM history"+where+" ORDER BY "+key+"started_at DESC,name DESC LIMIT ? OFFSET ?", append(args, size, start)...)
	if err != nil {
		return out, false
	}
	defer rows.Close()
	var names []string
	var bind []any
	for rows.Next() {
		var name string
		if rows.Scan(&name) != nil {
			return out, false
		}
		names = append(names, name)
		bind = append(bind, name)
	}
	if rows.Err() != nil {
		return out, false
	}
	out.Builds = []Summary{}
	// Bound the IN list even for a deep page spanning several masters.
	for len(names) > 0 {
		n := min(len(names), 500)
		data := summaries(tx, master, " AND b.name IN (?"+strings.Repeat(",?", n-1)+")", bind[:n]...)
		for _, name := range names[:n] {
			v, ok := data[name]
			if !ok {
				return out, false
			}
			out.Builds = append(out.Builds, v.Summary)
		}
		names = names[n:]
		bind = bind[n:]
	}
	return out, true
}

func (s *Store) HistoryPage(master, filter, q, order string, page, size int) (HistoryWindow, bool) {
	if size < 1 || size > 200 {
		return HistoryWindow{}, false
	}
	if master != "" {
		return s.historyWindow(master, filter, q, order, page, size, false)
	}
	names, err := s.masters()
	if err != nil {
		return HistoryWindow{}, false
	}
	parts := make([]HistoryWindow, len(names))
	ok := make([]bool, len(names))
	parallelMasters(names, func(i int, name string) { parts[i], ok[i] = s.historyWindow(name, filter, q, order, page, size, true) })
	out := HistoryWindow{Builds: []Summary{}}
	for i, h := range parts {
		if !ok[i] {
			return HistoryWindow{}, false
		}
		out.Total += h.Total
		out.Ports += h.Ports
		out.Running += h.Running
		out.Completed += h.Completed
		out.Failed += h.Failed
		out.Builds = append(out.Builds, h.Builds...)
	}
	Sort(out.Builds)
	SortHistory(out.Builds, order)
	start := (min(max(page, 1), max(1, (out.Total+size-1)/size)) - 1) * size
	out.Builds = out.Builds[start:min(start+size, len(out.Builds))]
	return out, true
}

func SortHistory(list []Summary, key string) {
	slices.SortStableFunc(list, func(a, b Summary) int {
		if strings.HasPrefix(key, "-") {
			a, b = b, a
		}
		switch strings.TrimPrefix(key, "-") {
		case "master":
			return cmp.Compare(a.Master, b.Master)
		case "name":
			return cmp.Compare(a.Name, b.Name)
		case "status":
			return cmp.Compare(a.State(), b.State())
		case "failed":
			return cmp.Compare(a.Count("failed"), b.Count("failed"))
		case "started":
			return cmp.Compare(Number(a.Started), Number(b.Started))
		}
		return 0
	})
}
