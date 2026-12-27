package build

import (
	"bufio"
	"cmp"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"unicode/utf8"

	"poudriere/internal/storage"
)

// Store is rooted at POUDRIERE_DATA/logs/bulk. Each build and log directory
// gets its own narrower root. A user-controlled path is never joined to an
// absolute path and then reopened after validation.
type Store struct {
	masterNames []string
	masterStamp string
	coverage    map[string]coverage
	root        *os.Root
	mu          sync.Mutex
	readers     map[string]*storage.DB
}

func Open(path string) (*Store, error) {
	r, err := os.OpenRoot(path)
	if err != nil {
		return nil, err
	}
	return &Store{root: r, readers: make(map[string]*storage.DB)}, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	var err error
	for _, db := range s.readers {
		err = errors.Join(err, db.Close())
	}
	s.readers = nil
	return errors.Join(err, s.root.Close())
}

func Valid(name string) bool {
	return name != "" && !strings.HasPrefix(name, ".") && name != "latest-per-pkg" &&
		utf8.ValidString(name) && !strings.ContainsAny(name, "/\\\x00\r\n")
}

// ValidBuildName excludes aliases that are only valid as read selectors.
func ValidBuildName(name string) bool { return Valid(name) && !alias(name) }

func alias(name string) bool { return name == "latest" || name == "latest-done" }
func dir(r *os.Root, name string) (*os.Root, error) {
	if !Valid(name) {
		return nil, fs.ErrNotExist
	}
	st, err := r.Lstat(name)
	if err != nil || !st.IsDir() {
		return nil, fs.ErrNotExist
	}
	return r.OpenRoot(name)
}

func regular(r *os.Root, name string) (*os.File, error) {
	f, err := r.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK|syscall.O_NOFOLLOW, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() {
		f.Close()
		return nil, fs.ErrNotExist
	}
	return f, nil
}

func small(r *os.Root, name string) string {
	f, err := regular(r, ".poudriere."+name)
	if err != nil {
		return ""
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, 65536))
	if err != nil {
		return ""
	}
	return strings.TrimRight(string(data), "\r\n")
}

func decode(r *os.Root, name string, v any) bool {
	f, err := regular(r, name)
	if err != nil {
		return false
	}
	defer f.Close()
	return json.NewDecoder(io.LimitReader(f, 128<<20)).Decode(v) == nil
}

func resolve(r *os.Root, name string) string {
	if !alias(name) {
		return name
	}
	target, err := r.Readlink(name)
	target = strings.TrimPrefix(target, "./")
	if err != nil || alias(target) || !Valid(target) {
		return ""
	}
	return target
}

func (s *Store) openBuild(master, name string) (*os.Root, string, error) {
	m, err := dir(s.root, master)
	if err != nil {
		return nil, "", err
	}
	defer m.Close()
	name = resolve(m, name)
	b, err := dir(m, name)
	return b, name, err
}

func (s *Store) Log(master, name, file string) (*os.File, error) {
	if !Valid(file) || !strings.HasSuffix(file, ".log") {
		return nil, fs.ErrNotExist
	}
	b, _, err := s.openBuild(master, name)
	if err != nil {
		return nil, err
	}
	defer b.Close()
	logs, err := dir(b, "logs")
	if err != nil {
		return nil, err
	}
	defer logs.Close()
	return regular(logs, file)
}

// The per-package indexes are hard links created by _logfile. Keep this
// namespace separate from build names to avoid opening arbitrary files.
func (s *Store) LatestLog(master, port, version, file string) (*os.File, error) {
	if !Valid(file) || !strings.HasSuffix(file, ".log") {
		return nil, fs.ErrNotExist
	}
	r := s.root
	if master != "" {
		m, err := dir(r, master)
		if err != nil {
			return nil, err
		}
		defer m.Close()
		r = m
	}
	st, err := r.Lstat("latest-per-pkg")
	if err != nil || !st.IsDir() {
		return nil, fs.ErrNotExist
	}
	index, err := r.OpenRoot("latest-per-pkg")
	if err != nil {
		return nil, err
	}
	defer index.Close()
	if master != "" {
		return regular(index, file)
	}
	pkg, err := dir(index, port)
	if err != nil {
		return nil, err
	}
	defer pkg.Close()
	v, err := dir(pkg, version)
	if err != nil {
		return nil, err
	}
	defer v.Close()
	return regular(v, file)
}

var categories = []string{"built", "failed", "ignored", "skipped", "inspected", "fetched", "queued", "tobuild", "remaining"}

func summary(r *os.Root, master, name string) (Summary, error) {
	var s Summary
	mini := decode(r, ".data.mini.json", &s) && s.Name != ""
	if !mini {
		s = Summary{}
		if small(r, "buildname") == "" && small(r, "status") == "" {
			if !decode(r, ".data.json", &s) || s.Name == "" {
				return Summary{}, fs.ErrNotExist
			}
		}
	}
	// Directory names are the identities used for links, even if a build
	// has been copied, renamed or contains stale metadata.
	s.Master = master
	s.Name = name
	readSummary(r, &s)
	if s.Ended == "" && !s.Active() && s.Status != "" {
		if st, e := r.Stat(".poudriere.status"); e == nil && s.Started != "" {
			s.Ended = strconv.FormatInt(st.ModTime().Unix(), 10)
		}
	}
	return s, nil
}

func readSummary(r *os.Root, s *Summary) {
	for key, val := range map[string]*string{
		"jailname": &s.Jail, "ptname": &s.Tree, "setname": &s.Set, "status": &s.Status,
		"started": &s.Started, "ended": &s.Ended, "git_hash": &s.GitHash, "git_dirty": &s.GitDirty,
		"overlays": &s.Overlays, "svn_url": &s.SVN,
	} {
		if raw := small(r, key); raw != "" {
			*val = raw
		}
	}
	if s.Stats == nil {
		s.Stats = make(map[string]string)
	}
	for _, k := range categories {
		if v := small(r, "stats_"+k); v != "" {
			s.Stats[k] = v
		}
	}
}

func (s *Store) Summary(master, name string) (Summary, error) {
	r, name, err := s.openBuild(master, name)
	if err != nil {
		return Summary{}, err
	}
	defer r.Close()
	if sum, ok := s.indexSummary(r, master, name); ok {
		return sum, nil
	}
	b, err := summary(r, master, name)
	if err != nil {
		return Summary{}, err
	}
	refreshCounters(r, &b)
	return b, nil
}

func refreshCounters(r *os.Root, b *Summary) {
	// With HTML_JSON_UPDATE_INTERVAL=0, the old web coprocess never
	// refreshes the live counters. Derive them from the append-only lists.
	if st, e := r.Stat(".data.mini.json"); e != nil || st.Size() == 0 {
		for _, key := range []string{"built", "failed", "inspected", "ignored", "skipped", "fetched", "queued"} {
			if !b.Active() && b.Stats[key] != "" {
				continue
			}
			if n := countResults(r, key); n > b.Count(key) {
				b.Stats[key] = strconv.Itoa(n)
			}
		}
	}
}

// History excludes aliases. Latest follows the actual symlink, never the
// lexical order of hash and timestamp build names.
func (s *Store) History(master string) ([]Summary, error) {
	r, err := dir(s.root, master)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if list, ok := s.indexedHistory(r, master); ok {
		return list, nil
	}
	files, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		return nil, err
	}
	indexed := s.indexHistory(master)
	list := []Summary{}
	for _, f := range files {
		if !f.IsDir() || !Valid(f.Name()) || alias(f.Name()) {
			continue
		}
		if item, ok := indexed[f.Name()]; ok {
			if root, e := dir(r, f.Name()); e == nil {
				match := item.token == token(root)
				root.Close()
				if match {
					list = append(list, item.Summary)
					continue
				}
			}
		}
		if b, e := s.Summary(master, f.Name()); e == nil {
			list = append(list, b)
		}
	}
	Sort(list)
	return list, nil
}

func Sort(list []Summary) {
	slices.SortStableFunc(list, func(a, b Summary) int {
		return cmp.Or(cmp.Compare(Number(b.Started), Number(a.Started)), cmp.Compare(b.Name, a.Name), cmp.Compare(a.Master, b.Master))
	})
}

func (s *Store) List(all bool) ([]Summary, error) {
	names, err := s.masters()
	if err != nil {
		return nil, err
	}
	groups := make([][]Summary, len(names))
	errs := make([]error, len(names))
	parallelMasters(names, func(i int, name string) {
		if all {
			groups[i], errs[i] = s.History(name)
		} else if b, e := s.Summary(name, "latest"); e == nil {
			groups[i] = []Summary{b}
		}
	})
	list := []Summary{}
	for i, g := range groups {
		if errs[i] != nil && !errors.Is(errs[i], fs.ErrNotExist) {
			return nil, errs[i]
		}
		list = append(list, g...)
	}
	Sort(list)
	return list, nil
}

func (s *Store) Read(master, name string) (*Build, error) { return s.read(master, name, true) }

// Activity returns builder state without materializing large port lists.
func (s *Store) Activity(master, name string) (*Build, error) { return s.read(master, name, false) }

// Managed reports whether this run has a Go build plan. An abandoned
// builder jail can outlive the coordinator that wrote the plan.
func (s *Store) Managed(master, name string) bool {
	r, _, err := s.openBuild(master, name)
	if err != nil {
		return false
	}
	defer r.Close()
	if token(r) != "" {
		return true
	}
	info, err := r.Lstat(".plan.json")
	return err == nil && info.Mode().IsRegular()
}

func (s *Store) read(master, name string, ports bool) (*Build, error) {
	r, name, err := s.openBuild(master, name)
	if err != nil {
		return nil, err
	}
	defer r.Close()
	if b, ok := s.indexBuild(r, master, name, ports); ok {
		return b, nil
	}
	sum, err := summary(r, master, name)
	if err != nil {
		return nil, err
	}
	b := &Build{Summary: sum}
	return readDetails(r, b, ports, false)
}

func readDetails(r *os.Root, b *Build, ports, raw bool) (*Build, error) {
	files, err := fs.ReadDir(r.FS(), ".")
	if err != nil {
		return nil, err
	}
	for _, f := range files {
		if strings.HasPrefix(f.Name(), ".poudriere.ports.") {
			raw = true
			break
		}
	}
	if !raw {
		var archived Build
		if decode(r, ".data.json", &archived) {
			b.Ports = archived.Ports
			b.Snap = archived.Snap
			b.Jobs = archived.Jobs
		}
	}
	if b.Ports == nil {
		b.Ports = make(map[string][]Port)
	}
	if b.Snap == nil {
		b.Snap = make(map[string]string)
	}
	for _, key := range []string{"elapsed", "now", "loadavg", "swapinfo"} {
		if v := small(r, "snap_"+key); v != "" {
			b.Snap[key] = v
		}
	}
	var jobs []Job
	for _, f := range files {
		id, ok := strings.CutPrefix(f.Name(), ".poudriere.status.")
		if !ok || strings.ContainsAny(id, ".%") || !Valid(id) {
			continue
		}
		v := small(r, "status."+id)
		if v == "" {
			continue
		}
		parts := strings.SplitN(v, ":", 6)
		j := Job{ID: id, Status: v}
		if len(parts) >= 3 {
			parts = append(parts, "", "")
			j.Status = parts[0]
			j.Origin, j.Flavor, _ = strings.Cut(parts[1], "@")
			j.Package, j.Started, j.Elapsed = parts[2], parts[3], parts[4]
		}
		jobs = append(jobs, j)
	}
	if jobs != nil {
		b.Jobs = jobs
	}
	if !ports {
		refreshCounters(r, &b.Summary)
		return b, nil
	}
	for _, k := range categories {
		if !raw {
			break
		}
		ports, err := readPorts(r, k)
		if err != nil {
			return nil, err
		}
		if len(ports) > 0 {
			b.Ports[k] = ports
		}
	}
	b.Skipped = make(map[string]int)
	for k, ports := range b.Ports {
		count := len(ports)
		if k == "skipped" {
			seen := make(map[string]bool)
			for _, p := range ports {
				b.Skipped[p.Depends]++
				seen[p.Origin+"@"+p.Flavor] = true
			}
			count = len(seen)
		}
		if count > b.Count(k) {
			b.Stats[k] = strconv.Itoa(count)
		}
	}
	return b, nil
}

func countResults(r *os.Root, key string) int {
	f, err := regular(r, ".poudriere.ports."+key)
	if err != nil {
		return 0
	}
	defer f.Close()
	var n int
	seen := map[string]bool{}
	scan := portScanner(f)
	for scan.Scan() {
		if len(scan.Bytes()) == 0 {
			continue
		}
		if key == "skipped" {
			origin, _ := word(scan.Text())
			if seen[origin] {
				continue
			}
			seen[origin] = true
		}
		n++
	}
	return n
}

func readPorts(r *os.Root, k string) ([]Port, error) {
	f, err := regular(r, ".poudriere.ports."+k)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	var ports []Port
	scan := portScanner(f)
	for scan.Scan() {
		if p, ok := parsePort(k, scan.Text()); ok {
			ports = append(ports, p)
		}
	}
	return ports, scan.Err()
}

func portScanner(f *os.File) *bufio.Scanner {
	scan := bufio.NewScanner(f)
	// Ignore the trailing fragment of an append in progress.
	scan.Split(func(data []byte, atEOF bool) (int, []byte, error) {
		if atEOF && len(data) > 0 && data[len(data)-1] != '\n' {
			return 0, nil, bufio.ErrFinalToken
		}
		return bufio.ScanLines(data, atEOF)
	})
	scan.Buffer(nil, 1<<20)
	return scan
}

func word(line string) (string, string) {
	line = strings.TrimLeft(line, " \t")
	if i := strings.IndexAny(line, " \t"); i >= 0 {
		return line[:i], strings.TrimLeft(line[i:], " \t")
	}
	return line, ""
}

func parsePort(kind, line string) (Port, bool) {
	origin, tail := word(line)
	pkg, rest := word(tail)
	if origin == "" || pkg == "" {
		return Port{}, false
	}
	if kind == "remaining" {
		return Port{Package: origin, Status: pkg}, true
	}
	return portFields(kind, origin, pkg, rest), true
}

func portFields(kind, origin, pkg, rest string) Port {
	p := Port{Package: pkg}
	p.Origin, p.Flavor, _ = strings.Cut(origin, "@")
	switch kind {
	case "built":
		p.Elapsed, _ = word(rest)
	case "failed":
		p.Phase, rest = word(rest)
		p.Error, rest = word(rest)
		p.Elapsed, _ = word(rest)
	case "skipped":
		p.Depends, _ = word(rest)
	case "ignored", "inspected", "queued":
		p.Reason = rest
	}
	return p
}
