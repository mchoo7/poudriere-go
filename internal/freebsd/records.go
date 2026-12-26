package freebsd

import (
	"crypto/rand"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"poudriere/internal/build"
	"poudriere/internal/engine"
	"poudriere/internal/storage"
)

// The small receipt couples an on-disk generation to its database rows.
// Never infer ownership of a repository from its directory name alone.
type receipt struct {
	Token string `json:"sqlite_generation"`
}

func (r *Repository) database() (*storage.DB, error) {
	if r.db != nil {
		return r.db, nil
	}
	db, err := storage.Open(r.logRoot, r.master, true)
	if err != nil {
		return nil, err
	}
	r.db = db
	return db, nil
}

func (r *Repository) save(path string) (err error) {
	db, err := r.database()
	if err != nil {
		return err
	}
	var nonce [16]byte
	if _, err = rand.Read(nonce[:]); err != nil {
		return err
	}
	key := fmt.Sprintf("%x", nonce)
	state := "publishing"
	var m []byte
	if path == r.state {
		state = "staged"
		if r.migration != nil {
			m, err = json.Marshal(r.migration)
			if err != nil {
				return err
			}
		}
	}
	err = db.Update(func(tx *sql.Tx) error {
		gen, e := tx.Exec(`INSERT INTO repository_generations(token,repository,name,flat,state,migration,build_token)
 VALUES(?,?,?,?,?,?,(SELECT token FROM builds WHERE name=? AND state IN ('publishing','publishing_dependencies')))`, key, r.repoID, r.generation, r.flat, state, m, strings.TrimPrefix(r.generation, ".real_"))
		if e != nil {
			return e
		}
		id, e := gen.LastInsertId()
		if e != nil {
			return e
		}
		return r.storePackages(tx, id)
	})
	if err != nil {
		return err
	}
	// Roll back an inventory that never acquired an on-disk receipt.
	installed := false
	defer func() {
		if !installed {
			_, e := db.Exec("DELETE FROM repository_generations WHERE token=?", key)
			err = errors.Join(err, e)
		}
	}()
	dir := filepath.Dir(path)
	f, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(receipt{key})
	if err = errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	installed = true
	if err = syncDirectory(dir); err != nil {
		return err
	}
	if path == r.state {
		r.stagedToken = key
		return r.finishPreparation()
	}
	return nil
}

func syncDirectory(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}

// Archives are synced when staged. pkg may subsequently move them into
// All/Hashed, create aliases and write new indexes. Flush the indexes
// and directory entries before installing the publication receipt.
func (r *Repository) syncGeneration() error {
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return err
	}
	defer root.Close()
	for _, name := range []string{"All", "All/Hashed", "Latest"} {
		st, e := root.Lstat(name)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return e
		}
		if !st.IsDir() {
			return fmt.Errorf("invalid repository directory %s", name)
		}
	}
	for _, name := range []string{"All/Hashed", "All", "Latest", "."} {
		dir, err := root.Open(name)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if name == "." || name == "Latest" {
			err = syncIndexes(root, dir, name)
		}
		if err = errors.Join(err, dir.Sync(), dir.Close()); err != nil {
			return err
		}
	}
	return nil
}

func syncIndexes(root *os.Root, dir *os.File, name string) error {
	entries, err := dir.ReadDir(-1)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if !entry.Type().IsRegular() || name == "." && !repoMetadata(entry.Name()) {
			continue
		}
		f, err := root.OpenFile(filepath.Join(name, entry.Name()), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
		if err != nil {
			return err
		}
		if err = errors.Join(f.Sync(), f.Close()); err != nil {
			return err
		}
	}
	return nil
}

func (r *Repository) storePackages(tx *sql.Tx, generation int64) error {
	writer, err := storage.PreparePackages(tx)
	if err != nil {
		return err
	}
	link, err := tx.Prepare("INSERT INTO generation_packages VALUES(?,?,?)")
	if err != nil {
		return err
	}
	// A new generation may include archives committed by earlier runs
	// of this build. Only publish the exact bytes that were verified.
	type output struct {
		id     sql.NullInt64
		digest string
	}
	outputs := make(map[string]output)
	rows, err := tx.Query(`SELECT o.pkgname,o.package_id,o.digest FROM repository_generations g
 JOIN builds b ON b.token=g.build_token JOIN jobs j ON j.build_id=b.id
 JOIN job_outputs o ON o.job_id=j.id WHERE g.id=? AND g.state='publishing' AND o.available=1`, generation)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		var o output
		if err := rows.Scan(&name, &o.id, &o.digest); err != nil {
			return err
		}
		outputs[name] = o
	}
	if err := rows.Err(); err != nil {
		return err
	}
	for name, rec := range r.current {
		o, exists := outputs[name]
		if exists && o.digest != rec.Digest {
			return fmt.Errorf("staged package changed before publication: %s", name)
		}
		id := o.id
		if !id.Valid {
			info, err := rec.Task.PackageRecord()
			if err != nil {
				return err
			}
			info.ABI, info.Flavor, info.Versionless = rec.ABI, rec.Flavor, rec.Versionless
			if rec.Libraries != nil {
				info.LibrariesKnown = true
				info.Provides, info.Requires = rec.Libraries.Provides, rec.Libraries.Requires
			}
			var artifact sql.NullInt64
			if rec.Digest != "" {
				var size *int64
				if st, err := os.Stat(filepath.Join(r.dir, "All", name+".pkg")); err == nil && st.Mode().IsRegular() {
					n := st.Size()
					size = &n
				}
				artifact.Int64, err = storage.Artifact(tx, name, rec.Digest, size)
				if err != nil {
					return err
				}
				artifact.Valid = true
			}
			id.Int64, err = writer.Add(name, rec.Digest, artifact, info)
			if err != nil {
				return err
			}
		}
		if _, err = link.Exec(generation, name, id.Int64); err != nil {
			return err
		}
	}
	return nil
}

// Load an inventory in a fixed number of queries, including for large
// dependency graphs. Legacy file inventories are still accepted.
func (r *Repository) load(data []byte, staged bool) (resumePlan, error) {
	return r.loadInventory(data, staged, false)
}

func (r *Repository) loadInventory(data []byte, staged, includeJobs bool) (resumePlan, error) {
	var p resumePlan
	var key receipt
	if json.Unmarshal(data, &key) != nil || key.Token == "" {
		if staged && json.Unmarshal(data, &p) == nil && p.Records != nil {
			return p, nil
		}
		if err := json.Unmarshal(data, &p.Records); err != nil || p.Records == nil {
			return p, errors.New("invalid saved repository plan")
		}
		return p, nil
	}
	db, err := r.database()
	if err != nil {
		return p, err
	}
	var gen int64
	var m []byte
	var state, name string
	err = db.QueryRow("SELECT id,migration,state,name FROM repository_generations WHERE repository=? AND token=?", r.repoID, key.Token).Scan(&gen, &m, &state, &name)
	if !staged && errors.Is(err, sql.ErrNoRows) {
		return resumePlan{Records: map[string]record{}}, nil
	}
	if err != nil {
		return p, fmt.Errorf("load repository generation: %w", err)
	}
	if staged && (state != "staged" || name != r.generation) || !staged && state == "staged" {
		return p, errors.New("repository generation mismatch")
	}
	if staged {
		r.stagedToken = key.Token
	}
	if len(m) > 0 {
		if err = json.Unmarshal(m, &p.Migration); err != nil {
			return p, err
		}
	}
	ids := "SELECT package_id FROM generation_packages WHERE generation_id=?1"
	if includeJobs {
		ids += ` UNION SELECT o.package_id FROM repository_generations g
 JOIN builds b ON b.token=g.build_token JOIN jobs j ON j.build_id=b.id
 JOIN job_outputs o ON o.job_id=j.id JOIN packages p ON p.id=o.package_id
 WHERE g.id=?1 AND o.available=1 AND o.digest=p.digest AND o.pkgname=p.pkgname`
	}
	rows, err := db.Query("SELECT p.id,p.pkgname,p.origin,p.abi,p.flavor,p.digest,p.inputs,p.versionless,p.libraries_known,p.attributes FROM packages p WHERE p.id IN ("+ids+")", gen)
	if err != nil {
		return p, err
	}
	defer rows.Close()
	records := map[int64]*record{}
	for rows.Next() {
		var id int64
		var rec record
		var known bool
		var attr []byte
		if err = rows.Scan(&id, &rec.Task.Package, &rec.Task.Origin, &rec.ABI, &rec.Flavor, &rec.Digest, &rec.Task.Inputs, &rec.Versionless, &known, &attr); err != nil {
			return p, err
		}
		pkg, origin := rec.Task.Package, rec.Task.Origin
		if err = json.Unmarshal(attr, &rec.Task); err != nil {
			return p, err
		}
		rec.Task.Package, rec.Task.Origin = pkg, origin
		if known {
			rec.Libraries = &libraryInfo{}
		}
		records[id] = &rec
	}
	if err = rows.Err(); err != nil {
		return p, err
	}
	for _, q := range []string{
		"SELECT package_id,kind,dependency FROM package_dependencies",
		"SELECT package_id,'option',value FROM package_options",
		"SELECT package_id,kind,name FROM package_libraries",
	} {
		rows, err = db.Query(q+" WHERE package_id IN ("+ids+") ORDER BY package_id,ordinal", gen)
		if err != nil {
			return p, err
		}
		defer rows.Close()
		for rows.Next() {
			var id int64
			var kind, v string
			if err = rows.Scan(&id, &kind, &v); err != nil {
				return p, err
			}
			rec := records[id]
			if rec == nil {
				return p, errors.New("missing package")
			}
			switch kind {
			case "build":
				rec.Task.Deps = append(rec.Task.Deps, v)
			case "run":
				rec.Task.Runtime = append(rec.Task.Runtime, v)
			case "option":
				rec.Task.Options = append(rec.Task.Options, v)
			case "requires", "provides":
				if rec.Libraries == nil {
					return p, errors.New("invalid library metadata")
				}
				if kind == "provides" {
					rec.Libraries.Provides = append(rec.Libraries.Provides, v)
				} else {
					rec.Libraries.Requires = append(rec.Libraries.Requires, v)
				}
			default:
				return p, errors.New("invalid package attribute")
			}
		}
		if err = rows.Err(); err != nil {
			return p, err
		}
	}
	if !staged && state == "publishing" {
		if err = r.markPublished(key.Token); err != nil {
			return p, err
		}
	}
	p.Records = make(map[string]record, len(records))
	for _, rec := range records {
		p.Records[rec.Task.Package] = *rec
	}
	return p, nil
}

func (r *Repository) published() error {
	if err := syncDirectory(r.root); err != nil {
		return err
	}
	marker := ".records_" + strings.TrimPrefix(r.generation, ".real_")
	if r.flat {
		marker = ".flat-records.json"
	}
	data, err := os.ReadFile(filepath.Join(r.root, marker))
	if err != nil {
		return err
	}
	var key receipt
	if err = json.Unmarshal(data, &key); err != nil || key.Token == "" {
		return errors.New("missing generation receipt")
	}
	return r.markPublished(key.Token)
}

func (r *Repository) markPublished(token string) error {
	db, err := r.database()
	if err != nil {
		return err
	}
	return db.Update(func(tx *sql.Tx) error {
		var name string
		var flat bool
		if e := tx.QueryRow("SELECT name,flat FROM repository_generations WHERE token=? AND repository=?", token, r.repoID).Scan(&name, &flat); e != nil {
			return e
		}
		if _, e := tx.Exec("UPDATE repository_generations SET state='published',published_at=unixepoch() WHERE token=?", token); e != nil {
			return e
		}
		_, e := tx.Exec("DELETE FROM repository_generations WHERE repository=? AND token<>? AND (name=? OR (? AND flat AND state='published'))", r.repoID, token, name, flat)
		return e
	})
}

// Archives validates every output, including subpackages. testport keeps
// its target private. A failed QA check may still have usable packages.
func (r *Repository) Archives(t engine.Task) (map[string]string, error) {
	if r.Testport && t.Test {
		return nil, nil
	}
	sums := map[string]string{}
	for _, pkg := range t.Archives() {
		sum, err := digest(r.dir, pkg, io.Discard)
		if err != nil {
			return nil, err
		}
		sums[pkg] = sum
	}
	return sums, nil
}

// RecoverPublication runs under the native master lock. The receipt must
// refer to the exact build and the generation actually visible to clients.
func (p *Pool) RecoverPublication(name, token string) (bool, error) {
	l := p.layout
	if l == nil {
		return false, nil
	}
	root := l.Packages
	lock, err := os.Open(root)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if err = syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		return false, err
	}
	gen := ".real_" + name
	marker := ".records_" + name
	latest, err := os.Readlink(filepath.Join(root, ".latest"))
	flat := os.IsNotExist(err)
	if flat {
		marker = ".flat-records.json"
	} else if err != nil || latest != gen {
		return false, err
	}
	data, err := readMarker(root, marker)
	if err != nil || data == "" {
		return false, err
	}
	var key receipt
	if json.Unmarshal([]byte(data), &key) != nil || key.Token == "" {
		return false, nil
	}
	r := &Repository{root: root, repoID: root, generation: gen, flat: flat, logRoot: filepath.Join(l.Settings.Data, "logs", "bulk"), master: p.Selectors.Master()}
	db, err := r.database()
	if err != nil {
		return false, err
	}
	defer db.Close()
	var matched bool
	err = db.QueryRow(`SELECT EXISTS(SELECT 1 FROM repository_generations
 WHERE repository=? AND token=? AND name=? AND flat=? AND build_token=? AND state IN ('publishing','published'))`,
		root, key.Token, gen, flat, token).Scan(&matched)
	if err != nil || !matched {
		return false, err
	}
	if err = syncDirectory(root); err != nil {
		return false, err
	}
	if !flat {
		// A shell import can be killed after the .latest switch but
		// before moving its old .building tree aside for rollback.
		var m []byte
		err = db.QueryRow(`SELECT migration FROM repository_generations WHERE repository=? AND name=? AND state='staged' AND migration IS NOT NULL ORDER BY id DESC LIMIT 1`, root, gen).Scan(&m)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return false, err
		}
		if len(m) > 0 {
			if err = json.Unmarshal(m, &r.migration); err != nil {
				return false, err
			}
			if _, err = os.Lstat(r.backupPath()); os.IsNotExist(err) {
				if err = r.checkMigration(); err != nil {
					return false, err
				}
				if err = os.Rename(filepath.Join(root, ".building"), r.backupPath()); err != nil {
					return false, err
				}
			} else if err != nil {
				return false, err
			}
		}
	}
	return true, r.markPublished(key.Token)
}

func (r *Repository) OutputSizes(t engine.Task) (map[string]int64, error) {
	sizes := map[string]int64{}
	root, err := os.OpenRoot(r.dir)
	if err != nil {
		return nil, err
	}
	defer root.Close()
	for _, pkg := range t.Archives() {
		st, e := root.Stat("All/" + pkg + ".pkg")
		if e != nil {
			return nil, e
		}
		sizes[pkg] = st.Size()
	}
	return sizes, nil
}

// Record why each member of the full plan was retained or queued. A cached
// intermediate port can remove an entire build-only dependency branch.
func (r *Repository) Describe(full, pending *engine.Graph, run *engine.Run) {
	run.StagedToken, run.ABI = r.stagedToken, r.abi
	run.PackageInfo = r.packageInfo
	run.Reused = map[string]bool{}
	run.RebuildReason = map[string]string{}
	queued := map[string]bool{}
	for _, pkg := range pending.Packages() {
		queued[pkg] = true
	}
	tasks := full.Tasks()
	byPackage := make(map[string]engine.Task, len(tasks))
	for _, t := range tasks {
		byPackage[t.Package] = t
	}
	for _, t := range tasks {
		if !queued[t.Package] {
			_, run.Reused[t.Package] = r.current[t.Package]
			continue
		}
		prev, found := r.previous[t.Package]
		switch {
		case t.Ignore != "":
			run.RebuildReason[t.Package] = t.Ignore
		case !found:
			run.RebuildReason[t.Package] = "no prior package"
		case prev.Digest == "" || prev.Task.Inputs != t.Inputs:
			run.RebuildReason[t.Package] = "package inputs changed"
		default:
			var deps []string
			// A new runtime dependency may already be in the repository.
			// In that case only the consumer appears in the queue.
			if r.CheckDeps && (!prev.Versionless || !alignDependencies(&prev.Task, t)) {
				deps = changedRuntime(prev.Task, t)
			}
			for _, dep := range t.Deps {
				producer := byPackage[dep]
				generic := t.Prefix == "" && producer.Origin != "ports-mgmt/pkg" && producer.Origin != "ports-mgmt/pkg-devel"
				if queued[dep] && !r.SkipRecursive && (generic || t.RequiresRuntime(producer)) {
					deps = append(deps, dep)
				}
			}
			if len(deps) > 0 {
				slices.Sort(deps)
				run.RebuildReason[t.Package] = "dependency changed: " + strings.Join(slices.Compact(deps), ", ")
			} else {
				run.RebuildReason[t.Package] = "package selected for rebuild"
			}
		}
	}
}

func changedRuntime(old, next engine.Task) []string {
	if slices.Equal(old.Runtime, next.Runtime) && maps.Equal(old.RuntimeOrigins, next.RuntimeOrigins) {
		return nil
	}
	before := make(map[string]string, len(old.Runtime))
	for _, name := range old.Runtime {
		before[name] = old.RuntimeOrigins[name]
	}
	var changed []string
	for _, name := range next.Runtime {
		if origin, ok := before[name]; !ok || origin != next.RuntimeOrigins[name] {
			changed = append(changed, name)
		}
		delete(before, name)
	}
	for name := range before {
		changed = append(changed, name)
	}
	return changed
}

// The master and repository locks are held and the saved plan is validated.
// Never admit archives left behind by an attempt without a committed digest.
func (r *Repository) DiscardOutput(t engine.Task, names []string) error {
	if r.Testport && t.Test {
		return nil
	}
	allowed := t.Archives()
	for _, name := range names {
		if !build.Valid(name) || !slices.Contains(allowed, name) {
			return fmt.Errorf("unexpected archive %q for %s", name, t.Package)
		}
	}
	all := filepath.Join(r.dir, "All")
	st, err := os.Lstat(all)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !st.IsDir() {
		return errors.New("unsafe staging directory")
	}
	dir, err := os.OpenRoot(all)
	if err != nil {
		return err
	}
	defer dir.Close()
	for _, name := range names {
		path := name + ".pkg"
		st, e := dir.Lstat(path)
		if os.IsNotExist(e) {
			continue
		}
		if e != nil {
			return e
		}
		if !st.Mode().IsRegular() && st.Mode()&os.ModeSymlink == 0 {
			return fmt.Errorf("invalid archive %s", path)
		}
		if e = dir.Remove(path); e != nil {
			return e
		}
	}
	return syncDirectory(all)
}

// The coordinator consumes the worker's manifest after hashing the staged
// archive. An inspected, byte-identical package can retain its old metadata.
func (r *Repository) packageInfo(name, digest string, p *storage.Package) {
	p.Versionless = r.checks != nil && len(p.Runtime) != 0
	var value any
	if r.manifests != nil {
		value, _ = r.manifests.LoadAndDelete(name)
	}
	if value != nil {
		m := value.(manifest)
		p.ABI = m.ABI
		if flavor := m.Annotations["flavor"]; flavor != "" {
			p.Flavor = flavor
		}
		p.LibrariesKnown = true
		p.Requires, p.Provides = m.Requires, m.Provides
		p.Versionless = m.versionless(p.Versionless)
	} else if old, ok := r.previous[name]; ok && old.Digest == digest {
		if old.ABI != "" {
			p.ABI = old.ABI
		}
		p.Versionless = old.Versionless
		if old.Libraries != nil {
			p.LibrariesKnown = true
			p.Requires, p.Provides = old.Libraries.Requires, old.Libraries.Provides
		}
	}
}

// Reuse an unpublished generation only until a newer repository has been
// published. The receipt and SQLite job records, never an All/ directory
// scan, identify the completed outputs. Normal incremental checks still
// verify port inputs and archive digests when copying them.
func (r *Repository) pendingInventory() (string, map[string]record, error) {
	db := r.db
	if db == nil {
		var err error
		db, err = storage.Open(r.logRoot, r.master, false)
		if os.IsNotExist(err) {
			return "", nil, nil
		}
		if err != nil {
			return "", nil, err
		}
		defer db.Close()
	}
	var name, token string
	err := db.QueryRow(`SELECT g.name,g.token FROM repository_generations g
 JOIN builds b ON b.token=g.build_token
 WHERE g.repository=?1 AND g.flat=0 AND g.state='staged' AND g.name<>?2
 AND b.state IN ('completed','interrupted','crashed') AND b.deleting=0
 AND g.id>coalesce((SELECT max(id) FROM repository_generations WHERE repository=?1 AND state='published'),0)
 ORDER BY g.id DESC LIMIT 1`, r.repoID, r.generation).Scan(&name, &token)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil, nil
	}
	if err != nil {
		return "", nil, err
	}
	buildName, ok := strings.CutPrefix(name, ".real_")
	if !ok || !build.Valid(buildName) {
		return "", nil, errors.New("invalid staged generation")
	}
	path := filepath.Join(r.root, name)
	if dir, e := realDir(path); e != nil || dir != path {
		return "", nil, nil
	}
	if marker, e := readMarker(path, ".buildname"); e != nil || marker != buildName {
		return "", nil, nil
	}
	cache, err := readMarker(r.root, ".cache_"+buildName)
	var rec receipt
	if err != nil || json.Unmarshal([]byte(cache), &rec) != nil || rec.Token != token {
		return "", nil, nil
	}
	previous := *r
	previous.generation, previous.db = name, db
	saved, err := previous.loadInventory([]byte(cache), true, true)
	if err != nil {
		return "", nil, err
	}
	return path, saved.Records, nil
}
