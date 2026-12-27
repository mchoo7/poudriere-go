package freebsd

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"poudriere/internal/build"
	"poudriere/internal/engine"
	"poudriere/internal/storage"
)

// Repository isolates a native build from previously published packages.
// Its lock covers planning, workers and publication. Only the generation
// directory, never the lock, cache records or .latest, is mounted writable.
type Repository struct {
	manifests                    *sync.Map // package name -> manifest collected inside its builder jail
	stagedToken                  string
	db                           *storage.DB
	logRoot, master, repoID      string
	Original                     *engine.LegacyBuild
	migration                    *migration
	created                      bool
	maintenance                  os.FileInfo // private, non-resumable repo/pkgclean stage
	checks                       *libraryChecks
	keepUnknown, trim            bool
	DeleteUnqueued               bool
	importRecords                func(string, map[string]record, []string) error
	abi, jailVersion             string
	checkOptions, VerboseOptions bool
	Message                      func(string, ...any)
	flat                         bool
	keepGenerations              int
	PruneRestricted              bool
	cleaning                     os.FileInfo // identity of a selected shell .building directory
	Force                        []string
	CheckDeps                    bool
	removed                      map[string]bool
	Testport                     bool
	SkipRecursive                bool
	lock                         *os.File
	root, dir, generation, state string
	previous                     map[string]record
	current                      map[string]record
}

type record struct {
	Libraries   *libraryInfo `json:",omitempty"`
	Versionless bool         `json:",omitempty"`
	Task        engine.Task
	Digest      string
	ABI         string `json:",omitempty"`
	Flavor      string `json:",omitempty"`
	extension   string
}

// A second interruption can happen between copying a shell generation,
// committing the journal and publishing. Remember which directory we
// adopted and which packages were already complete across all three steps.
type migration struct {
	// nil identifies older, exact-name resume records.
	SourceName    *string
	Device, Inode uint64
	Flat          bool
	Archives      map[string]string
}

type resumePlan struct {
	Records   map[string]record `json:".records"`
	Migration *migration        `json:".migration,omitempty"`
}

func (r *Repository) checkMigration() error {
	m := r.migration
	if m == nil {
		return nil
	}
	if m.Flat != r.flat {
		return errors.New("repository layout changed during migration")
	}
	if m.Flat {
		return nil
	}
	dir := filepath.Join(r.root, ".building")
	st, err := os.Lstat(dir)
	if err != nil || !st.IsDir() {
		return errors.New("missing or unsafe original .building repository")
	}
	id := st.Sys().(*syscall.Stat_t)
	name, err := readMarker(dir, ".buildname")
	expected := strings.TrimPrefix(r.generation, ".real_")
	if m.SourceName != nil {
		expected = *m.SourceName
	}
	if uint64(id.Dev) != m.Device || uint64(id.Ino) != m.Inode || err != nil || name != expected {
		return errors.New("original .building repository changed during migration")
	}
	if _, err := os.Lstat(r.backupPath()); !os.IsNotExist(err) {
		return errors.New("original build backup already exists")
	}
	return nil
}

func (r *Repository) backupPath() string {
	return filepath.Join(r.root, ".resumed_"+strings.TrimPrefix(r.generation, ".real_"))
}

func (r record) suffix() string {
	if r.extension != "" {
		return r.extension
	}
	return ".pkg"
}

func (p *Pool) Repository(ctx context.Context, name string, dry bool) (*Repository, error) {
	if p.layout == nil {
		return nil, nil
	}
	logRoot, master := filepath.Join(p.layout.Settings.Data, "logs", "bulk"), p.Selectors.Master()
	if p.layout.Settings.Data == "" {
		logRoot, master = p.layout.Packages, "repository"
	}
	r, err := repositoryAt(p.layout.Packages, name, dry, logRoot, master)
	if err == nil {
		r.jailVersion = p.layout.JailVersion
		r.keepGenerations = p.layout.Settings.KeepGenerations
		r.flat = p.layout.Settings.FlatRepo
		r.keepUnknown = p.layout.Settings.KeepUnknown
		r.trim = !p.layout.Settings.KeepOrphanedDeps
		r.checkOptions = p.layout.Settings.CheckOptions
		r.VerboseOptions = p.layout.Settings.VerboseOptions
		if p.layout.Settings.Versionless {
			r.checks = &libraryChecks{base: baseLibraries(p.layout.Base), pending: map[string]bool{}, ignore: p.layout.Settings.OrphanIgnore}
		}
		major, _, _ := strings.Cut(p.layout.Release, ".")
		_, cpu := Arch(p.layout.Arch)
		if major != "" && cpu != "" {
			r.abi = "FreeBSD:" + major + ":" + cpu
		}
		r.importRecords = func(prior string, records map[string]record, unknown []string) error {
			return p.importManifests(ctx, prior, records, unknown)
		}
	}
	return r, err
}

func openRepository(root, name string, dry bool) (*Repository, error) {
	return repositoryAt(root, name, dry, root, "repository")
}
func repositoryAt(root, name string, dry bool, logRoot, master string) (*Repository, error) {
	if !build.Valid(name) {
		return nil, errors.New("invalid generation name")
	}
	lock, err := os.Open(root)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		lock.Close()
		return nil, fmt.Errorf("lock package repository: %w", err)
	}
	r := &Repository{manifests: new(sync.Map), logRoot: logRoot, master: master, repoID: root, CheckDeps: true, root: root, lock: lock, generation: ".real_" + name, current: map[string]record{}}
	ok := false
	defer func() {
		if !ok {
			r.Close()
		}
	}()
	r.dir = filepath.Join(root, r.generation)
	r.state = filepath.Join(root, ".cache_"+name)
	if latest, _ := os.Readlink(filepath.Join(root, ".latest")); !dry && latest == r.generation {
		return nil, errors.New("build name already published")
	}
	if dry {
		ok = true
		return r, nil
	}
	if st, err := os.Lstat(r.dir); os.IsNotExist(err) {
		if err = r.createGeneration(false); err != nil {
			return nil, err
		}
	} else {
		if err != nil {
			return nil, err
		}
		if !st.IsDir() {
			return nil, fmt.Errorf("unsafe generation path %q", r.dir)
		}
		_, recordErr := os.Lstat(filepath.Join(root, ".records_"+name))
		st, cacheErr := os.Lstat(r.state)
		if recordErr == nil {
			// A crash before the atomic switch can leave a prepared receipt.
			// Never resume a published or unrecognized generation.
			var key receipt
			data, e := os.ReadFile(filepath.Join(root, ".records_"+name))
			if e == nil && json.Unmarshal(data, &key) == nil && key.Token != "" {
				db, e := storage.Open(logRoot, master, false)
				if e == nil {
					var state string
					e = db.QueryRow("SELECT state FROM repository_generations WHERE token=? AND repository=? AND name=?", key.Token, root, r.generation).Scan(&state)
					db.Close()
					if e == nil && state == "publishing" {
						recordErr = os.ErrNotExist
					}
				}
			}
		}
		if os.IsNotExist(recordErr) && os.IsNotExist(cacheErr) {
			if err = r.restartPreparation(); err != nil {
				return nil, err
			}
		} else if !os.IsNotExist(recordErr) || cacheErr != nil || !st.Mode().IsRegular() {
			return nil, fmt.Errorf("repository generation %q exists and is not resumable", name)
		}
	}
	if dir, e := realDir(r.dir); e != nil || dir != r.dir {
		return nil, fmt.Errorf("unsafe generation path %q", r.dir)
	}
	ok = true
	return r, nil
}

func (r *Repository) Close() error {
	err := r.discardMaintenance()
	if err == nil && r.maintenance != nil {
		err = r.finishPreparation()
	}
	if r.db != nil {
		err = errors.Join(err, r.db.Close())
	}
	return errors.Join(err, r.lock.Close())
}

// Prune creates a private, one-shot stage. A failed catalog build or -NN
// leaves no resumable jobs. Never collect an installed or replaced tree.
func (r *Repository) discardMaintenance() error {
	if r.maintenance == nil {
		return nil
	}
	st, err := os.Lstat(r.dir)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if !os.SameFile(st, r.maintenance) {
		return errors.New("repository stage replaced")
	}
	latest, err := os.Readlink(filepath.Join(r.root, ".latest"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if latest == r.generation {
		return nil
	}
	if err = os.RemoveAll(r.dir); err != nil {
		return err
	}
	if !r.flat && r.db != nil {
		marker := filepath.Join(r.root, ".records_"+strings.TrimPrefix(r.generation, ".real_"))
		if err = os.Remove(marker); err != nil && !os.IsNotExist(err) {
			return err
		}
		_, err = r.db.Exec("DELETE FROM repository_generations WHERE repository=? AND name=? AND state='publishing' AND build_token IS NULL", r.repoID, r.generation)
		return err
	}
	return nil
}
func (r *Repository) Path() string { return r.dir }

func (p *Pool) LatestRepository() (string, error) {
	if p.layout == nil {
		return "/packages", nil
	}
	root := p.layout.Packages
	r := Repository{root: root, flat: p.layout.Settings.FlatRepo}
	path, err := r.prior()
	if err != nil {
		return "", err
	}
	if path == "" {
		return "", os.ErrNotExist
	}
	p.layout.Packages = path
	return path, nil
}

// In flat mode publication removes the private staging directory.
func (p *Pool) UsePublishedRepository(r *Repository) {
	p.layout.Packages = r.PublishedPath()
}

func (p *Pool) UseRepository(r *Repository) {
	p.checks = r.checks
	p.outputs = r
	if p.checks != nil {
		p.checks.runtime = map[string][]string{}
		for _, task := range p.tasks {
			for _, name := range task.Archives() {
				p.checks.runtime[name] = task.Runtime
			}
		}
		for name, rec := range r.current {
			if rec.Libraries != nil {
				p.checks.providers.Store(name, rec.Libraries.Provides)
			}
		}
	}
	p.layout.Packages = r.dir
}

func digest(dir, pkg string, dst io.Writer) (string, error) {
	return archiveDigest(dir, pkg, ".pkg", dst)
}

func archiveDigest(dir, pkg, ext string, dst io.Writer) (string, error) {
	r, err := os.OpenRoot(dir)
	if err != nil {
		return "", err
	}
	defer r.Close()
	path := "All/" + pkg + ext
	if st, e := r.Lstat(path); e == nil && st.Mode()&os.ModeSymlink != 0 {
		target, e := r.Readlink(path)
		if e != nil || !hashedAlias(pkg, target) {
			return "", errors.New("invalid hashed package alias")
		}
		if st, e := r.Lstat("All/Hashed"); e != nil || !st.IsDir() {
			return "", errors.New("invalid hash directory")
		}
		path = "All/" + target
		if st, e := r.Lstat(path); e != nil || !st.Mode().IsRegular() {
			return "", errors.New("invalid hashed archive")
		}
	}
	f, err := r.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", err
	}
	defer f.Close()
	fi, e := f.Stat()
	if e != nil || !fi.Mode().IsRegular() {
		return "", errors.New("invalid package file")
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(h, dst), f); err != nil {
		return "", err
	}
	// testport and incremental builds preserve the timestamps of the
	// archives that were carried over without rebuilding.
	if file, ok := dst.(*os.File); ok {
		if err := os.Chtimes(file.Name(), fi.ModTime(), fi.ModTime()); err != nil {
			return "", err
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil)), nil
}

// Seed packages from a published or explicitly resumed generation, in dependency
// order. A changed dependency invalidates all its consumers. Copy files
// so an untrusted build cannot modify an artifact via a shared hard link.
func (r *Repository) Prepare(g *engine.Graph, force map[string]bool, clean, dry bool) (*engine.Graph, error) {
	pending, err := r.prepare(g, force, clean, dry)
	// A refused migration must not strand the requested generation name.
	if err != nil && r.created && r.Original != nil {
		if _, e := os.Lstat(r.state); os.IsNotExist(e) {
			err = errors.Join(err, os.RemoveAll(r.dir))
		}
	}
	if err != nil || !r.trim {
		return pending, err
	}
	return pending.Trim(g)
}

// Apply the same comparison to a published package and to its staged
// copy on resume. The copy retains the original producer's metadata.
func (r *Repository) reusable(prev record, t engine.Task) bool {
	if prev.Digest == "" || t.Ignore != "" || r.Testport && t.Test {
		return false
	}
	if r.checkOptions && !slices.Equal(prev.Task.Options, t.Options) {
		return false
	}
	if prev.Versionless && (r.checks == nil || !alignDependencies(&prev.Task, t)) {
		return false
	}
	if t.Prefix != "" || !r.CheckDeps {
		prev.Task.Deps = t.Deps
	}
	if !r.CheckDeps {
		prev.Task.Runtime = t.Runtime
		prev.Task.RuntimeOrigins = t.RuntimeOrigins
	}
	// Bulk -t applies QA to new builds. Only testport always retests.
	prev.Task.Test = t.Test
	return engine.SameTask(prev.Task, t)
}

// Carried packages include unqueued ports that never appear in job_outputs.
// Their saved digests must still agree before resuming or publishing.
func (r *Repository) verifyCarried() error {
	for name, rec := range r.current {
		if !build.Valid(name) || rec.Task.Package != name {
			return errors.New("invalid saved package name")
		}
		sum, err := digest(r.dir, name, io.Discard)
		if err != nil {
			return fmt.Errorf("verify staged package %s: %w", name, err)
		}
		if rec.Digest == "" || sum != rec.Digest {
			return fmt.Errorf("staged package changed for %s, use another -B name", name)
		}
	}
	return nil
}

func (r *Repository) prepare(g *engine.Graph, force map[string]bool, clean, dry bool) (*engine.Graph, error) {
	if _, err := os.Stat(r.state); err == nil {
		if changed, e := r.changedJail(r.dir); e != nil {
			return nil, e
		} else if changed {
			return nil, errors.New("jail changed since the interrupted build, use another -B name")
		}
		// Preserve the original plan when resuming, even if .latest advanced.
		data, err := os.ReadFile(r.state)
		if err != nil {
			return nil, err
		}
		saved, err := r.load(data, true)
		if err != nil {
			return nil, err
		}
		r.current, r.migration = saved.Records, saved.Migration
		if err = r.checkMigration(); err != nil {
			return nil, err
		}
		if r.migration != nil {
			for name, want := range r.migration.Archives {
				if !build.Valid(name) {
					return nil, errors.New("invalid imported archive name")
				}
				if sum, e := digest(r.dir, name, io.Discard); e != nil || sum != want {
					return nil, fmt.Errorf("imported archive %s changed during migration", name)
				}
			}
		}
		if err = r.verifyCarried(); err != nil {
			return nil, err
		}
		return g.Incremental(func(t engine.Task) bool {
			if !r.reusable(r.current[t.Package], t) {
				return false
			}
			for _, name := range t.Archives() {
				if _, ok := r.current[name]; !ok {
					return false
				}
			}
			return true
		}, r.SkipRecursive)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	prior, err := r.prior()
	if err != nil {
		return nil, err
	}
	// A new name starts a new journal. Reuse packages through the ordinary
	// incremental checks without importing the previous job outcomes.
	if !r.flat && r.Original == nil {
		source, st, e := CleanupSource(r.root, false)
		if e != nil {
			return nil, e
		}
		if st != nil {
			name, e := readMarker(source, ".buildname")
			if e != nil {
				return nil, e
			}
			id := st.Sys().(*syscall.Stat_t)
			r.migration = &migration{Device: uint64(id.Dev), Inode: uint64(id.Ino), SourceName: &name}
			if e = r.checkMigration(); e != nil {
				return nil, e
			}
			prior = source
			if !clean && r.Message != nil {
				r.Message("Using packages from previously failed or uncommitted build: %s", prior)
			}
		}
	}
	if r.Original != nil {
		if clean || dry {
			return nil, errors.New("cannot clean or dry-run an original build while resuming it")
		}
		r.migration = &migration{Flat: r.flat, Archives: map[string]string{}}
		if !r.flat {
			prior = filepath.Join(r.root, ".building")
			st, err := os.Lstat(prior)
			if err != nil || !st.IsDir() {
				return nil, errors.New("missing or unsafe original .building repository")
			}
			id := st.Sys().(*syscall.Stat_t)
			r.migration.Device, r.migration.Inode = uint64(id.Dev), uint64(id.Ino)
		}
		name, err := readMarker(prior, ".buildname")
		if err != nil || name != strings.TrimPrefix(r.generation, ".real_") {
			return nil, errors.New("repository does not match the original build name")
		}
		if changed, err := r.changedJail(prior); changed || err != nil {
			return nil, errors.New("original jail version does not match the repository")
		}
		if err := r.checkMigration(); err != nil {
			return nil, err
		}
	}
	if !clean && !r.flat && r.migration == nil {
		path, pending, e := r.pendingInventory()
		if e != nil {
			return nil, e
		}
		if path != "" {
			if changed, e := r.changedJail(path); e != nil {
				return nil, e
			} else if !changed {
				prior, r.previous = path, pending
			}
		}
	}
	if !clean && prior != "" && prior != r.dir {
		if clean, err = r.changedJail(prior); err != nil {
			return nil, err
		}
	}
	if !clean && prior != "" && prior != r.dir {
		if r.previous == nil {
			r.previous, err = r.inventory(prior)
			if err != nil {
				return nil, err
			}
		}
		if r.checks != nil {
			r.checks.prior = prior
			r.checks.records = r.previous
		}
		tasks := g.Tasks()
		for _, t := range tasks {
			if r.Testport && t.Test {
				// The old target remains published, even when the private
				// test uses different options.
				continue
			}
			rec, found := r.previous[t.Package]
			if found && r.checkOptions && !slices.Equal(rec.Task.Options, t.Options) {
				if r.Message != nil {
					r.Message("Deleting %s: changed options", t.Package+rec.suffix())
					if r.VerboseOptions {
						r.Message("Pkg: %s", prettyOptions(rec.Task.Options))
						r.Message("New: %s", prettyOptions(t.Options))
					}
				}
				// Keep the digest for inventory but never reuse this record,
				// including older journals without an input fingerprint.
				rec.Digest = ""
				r.previous[t.Package] = rec
				continue
			}
			if rec.ABI != "" && rec.Task.Inputs == "" {
				r.adopt(t)
			}
		}
		if r.Original != nil {
			// These archives belong to completed jobs, not incremental
			// cache hits. Keep their tasks in the plan so the journal
			// restores counters, hook state and skip propagation.
			for _, t := range tasks {
				o, ok := r.Original.Results[t.Package]
				if !ok || o.Result != "built" && o.Result != "inspected" && o.Result != "fetched" {
					continue
				}
				if !engine.SameTask(r.previous[t.Package].Task, t) {
					return nil, fmt.Errorf("original package %s does not match current metadata", t.Package)
				}
				for _, name := range t.Archives() {
					rec := r.previous[name]
					if rec.Digest == "" {
						return nil, fmt.Errorf("missing original package %s", name)
					}
					if ok, e := r.copyPackage(prior, rec); e != nil || !ok {
						return nil, fmt.Errorf("cannot restore original package %s", name)
					}
					r.migration.Archives[name] = rec.Digest
				}
			}
		}
		if !dry {
			if r.keepUnknown {
				if err = r.preserveUnknown(prior); err != nil {
					return nil, err
				}
			}
			packages := map[string]bool{}
			origins := map[string]bool{}
			for _, t := range tasks {
				if r.Testport && t.Test {
					continue
				}
				for _, pkg := range t.Archives() {
					packages[pkg] = true
				}
				origins[t.Origin] = true
			}
			for pkg, v := range r.previous {
				if r.DeleteUnqueued || packages[pkg] || origins[v.Task.Origin] {
					continue
				}
				ok, e := r.copyPackage(prior, v)
				if e != nil {
					return nil, e
				}
				if !ok {
					return nil, fmt.Errorf("cannot preserve %s: checksum mismatch", pkg)
				}
				r.current[pkg] = v
			}
		}
	}
	var copyErr error
	pending, err := g.Incremental(func(t engine.Task) bool {
		if copyErr != nil {
			return false
		}
		if r.Original != nil {
			if _, done := r.Original.Results[t.Package]; done {
				return false
			}
		}
		origin, _, _ := strings.Cut(t.Origin, "@")
		if force[origin] || force[t.Origin] || force[origin+"@all"] || matchesBase(r.Force, t.Package) || !r.reusable(r.previous[t.Package], t) {
			return false
		}
		if r.checks != nil {
			for _, name := range t.Archives() {
				meta := r.previous[name].Libraries
				if meta == nil {
					return false
				}
				for _, lib := range meta.Requires {
					if !r.checks.base[lib] {
						r.checks.pending[t.Package] = true
						return false
					}
				}
			}
		}
		archives := t.Archives()
		if dry {
			// A rejected build tool can still disappear during Trim. Only
			// count archives that passed the same checks as a real build.
			if !cachedGroup(prior, t, r.previous) {
				return false
			}
			for _, name := range archives {
				r.current[name] = r.previous[name]
			}
			return true
		}
		for _, name := range archives {
			entry, has := r.previous[name]
			if !has || entry.Digest == "" {
				return false
			}
		}
		var valid bool
		for _, name := range archives {
			valid, copyErr = r.copyPackage(prior, r.previous[name])
			if !valid || copyErr != nil {
				for _, copied := range archives {
					if copied == name {
						break
					}
					delete(r.current, copied)
					_ = os.Remove(filepath.Join(r.dir, "All", copied+".pkg"))
				}
				return false
			}
			r.current[name] = r.previous[name]
		}
		return true
	}, r.SkipRecursive)
	if err != nil || copyErr != nil {
		return nil, errors.Join(err, copyErr)
	}
	if !dry {
		if err = r.stageIdentity(strings.TrimPrefix(r.generation, ".real_"), r.jailVersion); err != nil {
			return nil, err
		}
		if err = r.save(r.state); err != nil {
			return nil, err
		}
	}
	return pending, nil
}

func (r *Repository) copyPackage(prior string, prev record) (bool, error) {
	all := filepath.Join(r.dir, "All")
	if err := os.Mkdir(all, 0755); err == nil {
		if err = syncDirectory(r.dir); err != nil {
			return false, err
		}
	} else if !os.IsExist(err) {
		return false, err
	}
	if real, err := realDir(all); err != nil || real != all {
		return false, errors.New("unsafe All directory")
	}
	f, err := os.CreateTemp(all, ".pkg-*")
	if err != nil {
		return false, err
	}
	defer os.Remove(f.Name())
	sum, e := archiveDigest(prior, prev.Task.Package, prev.suffix(), f)
	if e == nil {
		err = errors.Join(f.Chmod(0644), f.Sync())
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return false, err
	}
	if e != nil && prev.Digest == "" {
		return false, e
	}
	if e != nil || prev.Digest != "" && sum != prev.Digest {
		return false, nil
	}
	file := prev.Task.Package + ".pkg"
	if err := os.Rename(f.Name(), filepath.Join(all, file)); err != nil {
		return false, err
	}
	if err := syncDirectory(all); err != nil {
		return false, err
	}
	if prev.Task.Origin == "ports-mgmt/pkg" || prev.Task.Origin == "ports-mgmt/pkg-devel" || prev.Task.Origin == "" && pkgName.MatchString(file) {
		root, err := os.OpenRoot(r.dir)
		if err != nil {
			return false, err
		}
		defer root.Close()
		if err = root.MkdirAll("Latest", 0755); err != nil {
			return false, err
		}
		if err = root.Symlink("../All/"+file, "Latest/pkg.pkg"); err != nil && !os.IsExist(err) {
			return false, err
		}
	}
	return true, nil
}

func (r *Repository) Publish(ctx context.Context, g *engine.Graph, built map[string]bool) error {
	if _, err := r.database(); err != nil {
		return err
	}
	if err := r.publish(ctx, g, built); err != nil {
		return err
	}
	if r.maintenance != nil {
		if err := r.finishPreparation(); err != nil {
			return err
		}
		r.maintenance = nil
	}
	return r.published()
}

func (r *Repository) publish(ctx context.Context, g *engine.Graph, built map[string]bool) error {
	if r.maintenance == nil {
		if err := r.finishPreparation(); err != nil {
			return err
		}
	}
	if err := r.checkMigration(); err != nil {
		return err
	}
	if err := r.verifyCarried(); err != nil {
		return err
	}
	for _, t := range g.Tasks() {
		if r.Testport && t.Test {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		if r.removed[t.Package] || !built[t.Package] && r.current[t.Package].Digest == "" {
			continue
		}
		for _, name := range t.Archives() {
			archive := t
			archive.Package = name
			rec, carried := r.current[name]
			if !carried {
				sum, err := digest(r.dir, name, io.Discard)
				if err != nil {
					return err
				}
				rec = record{Digest: sum, Versionless: r.checks != nil && len(t.Runtime) > 0}
				if r.checks != nil && r.previous[name].Digest == sum {
					rec = r.previous[name]
				}
			}
			rec.Task = archive
			r.current[name] = rec
		}
	}
	// A file left by an abandoned worker is not part of the inventory.
	// Do not expose an unverified package through .latest or the indexes.
	files, err := os.ReadDir(filepath.Join(r.dir, "All"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, file := range files {
		if name, ok := archiveName(file.Name()); ok && (file.Name() != name+".pkg" || r.current[name].Digest == "") {
			return fmt.Errorf("unexpected staged package %s", file.Name())
		}
	}
	if err := r.syncGeneration(); err != nil {
		return err
	}
	prior, err := r.prior()
	if err != nil {
		return err
	}
	if r.flat {
		if prior != "" && prior != r.root {
			return r.switchLayout()
		}
		return r.publishFlat()
	}
	if err := r.save(filepath.Join(r.root, ".records_"+strings.TrimPrefix(r.generation, ".real_"))); err != nil {
		return err
	}
	if prior == r.root {
		return r.switchLayout()
	}
	if err := r.aliases(); err != nil {
		return err
	}
	tmp := filepath.Join(r.root, ".latest.tmp")
	if err := os.Remove(tmp); err != nil && !os.IsNotExist(err) {
		return err
	}
	if err := os.Symlink(r.generation, tmp); err != nil {
		return err
	}
	if err := os.Rename(tmp, filepath.Join(r.root, ".latest")); err != nil {
		return err
	}
	if r.migration != nil {
		// The shell otherwise reuses stale .building contents on the next
		// invocation. Retain them for rollback, outside its staging path.
		from := filepath.Join(r.root, ".building")
		if err := r.checkMigration(); err != nil {
			return err
		}
		if err := os.Rename(from, r.backupPath()); err != nil {
			return err
		}
	}
	return r.expire()
}

// Only collect generations published by this engine. Legacy repositories,
// interrupted transactions and directory symlinks are never removal targets.
func (r *Repository) expire() error {
	if r.keepGenerations < 1 {
		return nil
	}
	type generation struct {
		name      string
		published time.Time
	}
	var old []generation
	entries, err := os.ReadDir(r.root)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		n, ok := strings.CutPrefix(entry.Name(), ".records_")
		if !ok || !build.Valid(n) || !entry.Type().IsRegular() || ".real_"+n == r.generation {
			continue
		}
		// A receipt can predate the .latest switch. Keep unpublished
		// generations resumable even when another build finishes first.
		if r.db != nil {
			var pending bool
			err := r.db.QueryRow("SELECT EXISTS(SELECT 1 FROM repository_generations WHERE repository=? AND name=? AND state='publishing')", r.repoID, ".real_"+n).Scan(&pending)
			if err != nil {
				return err
			}
			if pending {
				continue
			}
		}
		st, err := entry.Info()
		if err != nil {
			return err
		}
		dir, err := os.Lstat(filepath.Join(r.root, ".real_"+n))
		if err != nil || !dir.IsDir() {
			continue
		}
		old = append(old, generation{n, st.ModTime()})
	}
	slices.SortFunc(old, func(a, b generation) int { return b.published.Compare(a.published) })
	for _, item := range old[min(len(old), r.keepGenerations-1):] {
		if err = os.RemoveAll(filepath.Join(r.root, ".real_"+item.name)); err != nil {
			return err
		}
		if r.db != nil {
			if _, err = r.db.Exec("DELETE FROM repository_generations WHERE repository=? AND name=?", r.repoID, ".real_"+item.name); err != nil {
				return err
			}
		}
		for _, prefix := range []string{".cache_", ".records_"} {
			if err = os.Remove(filepath.Join(r.root, prefix+item.name)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

// inventory includes archives created before Go build records existed.
// Their manifests are inspected in a disposable jail before reuse.
func (r *Repository) inventory(prior string) (map[string]record, error) {
	rec := map[string]record{}
	if prior == "" {
		return rec, nil
	}
	name := strings.TrimPrefix(filepath.Base(prior), ".real_")
	records := ".records_" + name
	if prior == r.root {
		records = ".flat-records.json"
	}
	data, e := os.ReadFile(filepath.Join(r.root, records))
	if e == nil {
		saved, err := r.load(data, false)
		if err != nil {
			return nil, err
		}
		rec = saved.Records
	} else if !os.IsNotExist(e) {
		return nil, e
	}
	files := map[string]record{}
	all := filepath.Join(prior, "All")
	if st, e := os.Lstat(all); os.IsNotExist(e) {
		return files, nil
	} else if e != nil || !st.IsDir() {
		return nil, errors.New("invalid package directory")
	}
	entries, e := os.ReadDir(all)
	if e != nil {
		return nil, e
	}
	var unknown []string
	for _, entry := range entries {
		pkg, ok := archiveName(entry.Name())
		ext := filepath.Ext(entry.Name())
		if ext != ".pkg" {
			if _, exists := files[pkg]; exists {
				continue
			}
		}
		if !ok || (!entry.Type().IsRegular() && entry.Type()&os.ModeSymlink == 0) || !build.Valid(pkg) {
			continue
		}
		v, found := rec[pkg]
		v.extension = ext
		if found && v.Task.Package != pkg {
			return nil, errors.New("package record mismatch")
		}
		if !found {
			v.Task.Package = pkg
			v.Digest, e = archiveDigest(prior, pkg, ext, io.Discard)
			if e != nil {
				return nil, e
			}
		}
		files[pkg] = v
		if v.Task.Origin == "" || r.checks != nil && v.Libraries == nil {
			unknown = append(unknown, pkg)
		}
	}
	if len(unknown) > 0 && r.importRecords != nil {
		if err := r.importRecords(prior, files, unknown); err != nil {
			return nil, err
		}
	}
	return files, nil
}

func (r *Repository) Count() int { return len(r.current) }

// Prune stages a separate repository. The caller generates metadata and
// publishes only after the user has accepted the complete removal list.
func (r *Repository) Prune(selected map[string]bool, inverse, reverse bool, accept func([]string) bool) (bool, error) {
	return r.prune(selected, inverse, reverse, accept, false)
}

// Reindex always uses the published repository, including during a
// pending shell build. Only pkgclean operates on the pending packages.
func (r *Repository) Reindex() (bool, error) {
	return r.prune(nil, true, false, func([]string) bool { return true }, true)
}

func (r *Repository) prune(selected map[string]bool, inverse, reverse bool, accept func([]string) bool, published bool) (bool, error) {
	var prior string
	var e error
	if !published {
		prior, r.cleaning, e = CleanupSource(r.root, r.flat)
		if e != nil {
			return false, e
		}
	}
	if r.cleaning == nil {
		prior, e = r.prior()
	}
	if e != nil || prior == "" {
		return false, e
	}
	records, e := r.inventory(prior)
	if e != nil {
		return false, e
	}
	drop := map[string]bool{}
	for pkg := range records {
		if selected[pkg] == inverse || r.PruneRestricted && records[pkg].Task.Restricted {
			drop[pkg] = true
		}
	}
	for changed := reverse; changed; {
		changed = false
		for pkg, v := range records {
			if drop[pkg] {
				continue
			}
			for _, dep := range v.Task.Deps {
				if drop[dep] && (v.Task.Prefix == "" || v.Task.RequiresRuntime(records[dep].Task)) {
					drop[pkg] = true
					changed = true
					break
				}
			}
		}
	}
	var list []string
	for pkg := range drop {
		list = append(list, pkg+records[pkg].suffix())
	}
	if !accept(list) {
		return false, nil
	}
	// A repo or pkgclean invocation must preserve the identity of the
	// build, even if the registered jail has since been upgraded.
	buildName, e := readMarker(prior, ".buildname")
	if e != nil {
		return false, e
	}
	version, e := readMarker(prior, ".jailversion")
	if e != nil {
		return false, e
	}
	if _, e = os.Lstat(r.dir); !os.IsNotExist(e) {
		return false, fmt.Errorf("repository stage already exists: %s", r.dir)
	}
	if e = r.createGeneration(true); e != nil {
		return false, e
	}
	// pkgclean -A leaves an empty All directory for package consumers.
	if e = os.Mkdir(filepath.Join(r.dir, "All"), 0755); e != nil {
		return false, e
	}
	if e = r.stageIdentity(buildName, version); e != nil {
		return false, e
	}
	if r.keepUnknown {
		if e = r.preserveUnknown(prior); e != nil {
			return false, e
		}
	}
	for pkg, v := range records {
		if drop[pkg] {
			continue
		}
		ok, e := r.copyPackage(prior, v)
		if e != nil {
			return false, e
		}
		if !ok {
			return false, fmt.Errorf("checksum mismatch: %s", pkg)
		}
		r.current[pkg] = v
	}
	return true, nil
}

func (r *Repository) aliases() error {
	entries, e := os.ReadDir(r.dir)
	if e != nil {
		return e
	}
	for _, entry := range entries {
		name := entry.Name()
		if !publishedEntry(name) {
			continue
		}
		path := filepath.Join(r.root, name)
		target := ".latest/" + name
		if old, e := os.Readlink(path); e == nil && old == target {
			continue
		}
		if e = os.Symlink(target, path); e != nil {
			return fmt.Errorf("existing repository path %s: %w", path, e)
		}
	}
	return nil
}

// Keep the original graph so private worker repositories also contain
// cached dependencies elided from the scheduler's pending graph.
func (p *Pool) UsePlan(g *engine.Graph) {
	p.tasks = make(map[string]engine.Task)
	for _, t := range g.Tasks() {
		p.tasks[t.Package] = t
	}
}

func (p *Pool) inputPackages(shared, dest string, t engine.Task) error {
	if planned, ok := p.tasks[t.Package]; ok {
		t = planned
	}
	repo := Repository{dir: dest}
	copied := map[string]bool{}
	todo := append([]string(nil), t.Deps...)
	for len(todo) > 0 {
		name := todo[0]
		todo = todo[1:]
		if copied[name] {
			continue
		}
		dep, ok := p.tasks[name]
		if !ok {
			return fmt.Errorf("missing task for dependency %s", name)
		}
		if err := repo.copyGroup(shared, dep); err != nil {
			return fmt.Errorf("stage dependency %s: %w", name, err)
		}
		copied[name] = true
		// Installing an archive needs its runtime closure, not tools that
		// were used to compile it. Those may already have been trimmed.
		for _, child := range dep.Deps {
			if dep.Prefix == "" && dep.Runtime == nil || dep.RequiresRuntime(p.tasks[child]) {
				todo = append(todo, child)
			}
		}
	}
	return nil
}

func cachedGroup(dir string, t engine.Task, records map[string]record) bool {
	for _, pkg := range t.Archives() {
		v, ok := records[pkg]
		if !ok || v.Digest == "" {
			return false
		}
		sum, err := archiveDigest(dir, pkg, v.suffix(), io.Discard)
		if err != nil || sum != v.Digest {
			return false
		}
	}
	return true
}

func (r *Repository) copyGroup(src string, t engine.Task) error {
	var copied []string
	for _, pkg := range t.Archives() {
		entry := t
		entry.Package = pkg
		if _, err := r.copyPackage(src, record{Task: entry}); err != nil {
			for _, name := range copied {
				_ = os.Remove(filepath.Join(r.dir, "All", name+".pkg"))
			}
			return fmt.Errorf("copy package %s: %w", pkg, err)
		}
		copied = append(copied, pkg)
	}
	return nil
}

func matchesBase(patterns []string, pkg string) bool {
	base := pkg
	if i := strings.LastIndexByte(pkg, '-'); i >= 0 {
		base = pkg[:i]
	}
	for _, pattern := range patterns {
		if ok, _ := filepath.Match(pattern, base); ok {
			return true
		}
	}
	return false
}

// Remove restricted packages from the staged generation before indexing.
// They are available for dependencies during the build.
func (r *Repository) CleanRestricted(graph *engine.Graph, built map[string]bool) error {
	r.removed = map[string]bool{}
	for pkg, rec := range r.current {
		if rec.Task.Restricted {
			r.removed[pkg] = true
		}
	}
	for _, t := range graph.Tasks() {
		if t.Restricted && built[t.Package] {
			for _, pkg := range t.Archives() {
				r.removed[pkg] = true
			}
		}
	}
	for pkg := range r.removed {
		if err := os.Remove(filepath.Join(r.dir, "All", pkg+".pkg")); err != nil && !os.IsNotExist(err) {
			return err
		}
		delete(r.current, pkg)
	}
	return nil
}

func archiveName(name string) (string, bool) {
	ext := filepath.Ext(name)
	switch ext {
	case ".pkg", ".txz", ".tzst", ".tbz", ".tgz":
		return strings.TrimSuffix(name, ext), true
	}
	return "", false
}

// Keep unrelated regular files when a layout is converted or an atomic
// repository is rotated. Never stage an unknown link or a special file.
func (r *Repository) preserveUnknown(prior string) error {
	src, err := os.OpenRoot(filepath.Join(prior, "All"))
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	defer src.Close()
	files, err := os.ReadDir(src.Name())
	if err != nil {
		return err
	}
	for _, entry := range files {
		name := entry.Name()
		if _, ok := archiveName(name); ok || !entry.Type().IsRegular() {
			continue
		}
		if err = os.MkdirAll(filepath.Join(r.dir, "All"), 0755); err != nil {
			return err
		}
		if err = copyUnknownFile(src, r.dir, name); err != nil {
			return err
		}
	}
	return nil
}

func copyUnknownFile(src *os.Root, dest, name string) error {
	f, err := src.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	if st, e := f.Stat(); e != nil || !st.Mode().IsRegular() {
		return errors.New("invalid file in package repository")
	}
	r, err := os.OpenRoot(dest)
	if err != nil {
		return err
	}
	defer r.Close()
	out, err := r.OpenFile(filepath.Join("All", name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
	if err != nil {
		return err
	}
	_, err = io.Copy(out, f)
	return errors.Join(err, out.Close())
}

// Only read small, ordinary files from the selected generation. The
// public aliases point through .latest, which may change between runs.
func readMarker(dir, name string) (string, error) {
	if dir == "" {
		return "", nil
	}
	f, err := os.OpenFile(filepath.Join(dir, name), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if os.IsNotExist(err) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() || info.Size() > 4096 {
		return "", fmt.Errorf("invalid repository marker %s", name)
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	return strings.TrimSpace(string(data)), err
}

func (r *Repository) changedJail(dir string) (bool, error) {
	prev, err := readMarker(dir, ".jailversion")
	return prev != "" && r.jailVersion != "" && prev != r.jailVersion, err
}

func (r *Repository) stageIdentity(buildName, version string) error {
	for name, value := range map[string]string{".buildname": buildName, ".jailversion": version} {
		if value == "" {
			continue
		}
		f, err := os.OpenFile(filepath.Join(r.dir, name), os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0644)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(f, value)
		if e := errors.Join(err, f.Sync(), f.Close()); e != nil {
			return e
		}
	}
	return syncDirectory(r.dir)
}

func prettyOptions(options []string) string {
	keys := make([]string, 0, len(options))
	for _, option := range options {
		key, value, _ := strings.Cut(option, "=")
		switch value {
		case "on", "true":
			keys = append(keys, "+"+key)
		case "off", "false":
			keys = append(keys, "-"+key)
		}
	}
	return strings.Join(keys, " ")
}
