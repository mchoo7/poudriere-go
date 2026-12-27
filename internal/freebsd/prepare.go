package freebsd

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"poudriere/internal/build"
	"poudriere/internal/engine"
)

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
		return r.resume(g)
	} else if !os.IsNotExist(err) {
		return nil, err
	}
	prior, err := r.selectSource(clean, dry)
	if err != nil {
		return nil, err
	}
	tasks := g.Tasks()
	if prior != "" {
		if err = r.loadSource(prior, tasks); err != nil {
			return nil, err
		}
		if r.Original != nil {
			if err = r.restoreOriginal(prior, tasks); err != nil {
				return nil, err
			}
		}
		if !dry {
			if err = r.preserveUnqueued(prior, tasks); err != nil {
				return nil, err
			}
		}
	}
	// A checksum miss invalidates consumers. Decide and stage one group
	// at a time so each archive needs only one read.
	reused := make(map[string]bool)
	for _, t := range tasks {
		if !r.SkipRecursive && !g.CanReuse(t, reused) || !r.eligible(t, force) {
			continue
		}
		ok, err := r.stageGroup(prior, t, dry)
		if err != nil {
			return nil, err
		}
		if ok {
			reused[t.Package] = true
		}
	}
	pending, err := g.AfterReuse(reused)
	if err != nil || dry {
		return pending, err
	}
	if err = r.stageIdentity(strings.TrimPrefix(r.generation, ".real_"), r.jailVersion); err != nil {
		return nil, err
	}
	if err = r.save(r.state); err != nil {
		return nil, err
	}
	return pending, nil
}

func (r *Repository) resume(g *engine.Graph) (*engine.Graph, error) {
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
}

// selectSource keeps exact-name migration distinct from opportunistic
// reuse. Only an exact match restores the old job outcomes.
func (r *Repository) selectSource(clean, dry bool) (string, error) {
	prior, err := r.prior()
	if err != nil {
		return "", err
	}
	// A new name starts a new journal. Reuse packages through the ordinary
	// incremental checks without importing the previous job outcomes.
	if !r.flat && r.Original == nil {
		source, st, e := CleanupSource(r.root, false)
		if e != nil {
			return "", e
		}
		if st != nil {
			name, e := readMarker(source, ".buildname")
			if e != nil {
				return "", e
			}
			id := st.Sys().(*syscall.Stat_t)
			r.migration = &migration{Device: uint64(id.Dev), Inode: uint64(id.Ino), SourceName: &name}
			if e = r.checkMigration(); e != nil {
				return "", e
			}
			prior = source
			if !clean && r.Message != nil {
				r.Message("Using packages from previously failed or uncommitted build: %s", prior)
			}
		}
	}
	if r.Original != nil {
		if clean || dry {
			return "", errors.New("cannot clean or dry-run an original build while resuming it")
		}
		r.migration = &migration{Flat: r.flat, Archives: map[string]string{}}
		if !r.flat {
			prior = filepath.Join(r.root, ".building")
			st, err := os.Lstat(prior)
			if err != nil || !st.IsDir() {
				return "", errors.New("missing or unsafe original .building repository")
			}
			id := st.Sys().(*syscall.Stat_t)
			r.migration.Device, r.migration.Inode = uint64(id.Dev), uint64(id.Ino)
		}
		name, err := readMarker(prior, ".buildname")
		if err != nil || name != strings.TrimPrefix(r.generation, ".real_") {
			return "", errors.New("repository does not match the original build name")
		}
		if changed, err := r.changedJail(prior); changed || err != nil {
			return "", errors.New("original jail version does not match the repository")
		}
		if err := r.checkMigration(); err != nil {
			return "", err
		}
	}
	if !clean && !r.flat && r.migration == nil {
		path, pending, e := r.pendingInventory()
		if e != nil {
			return "", e
		}
		if path != "" {
			if changed, e := r.changedJail(path); e != nil {
				return "", e
			} else if !changed {
				prior, r.previous = path, pending
			}
		}
	}
	if !clean && prior != "" && prior != r.dir {
		if clean, err = r.changedJail(prior); err != nil {
			return "", err
		}
	}
	if clean || prior == r.dir {
		return "", nil
	}
	return prior, nil
}

func (r *Repository) loadSource(prior string, tasks []engine.Task) error {
	var err error
	if r.previous == nil {
		r.previous, err = r.inventory(prior)
		if err != nil {
			return err
		}
	}
	if r.checks != nil {
		r.checks.prior = prior
		r.checks.records = r.previous
	}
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
	return nil
}

func (r *Repository) restoreOriginal(prior string, tasks []engine.Task) error {
	// These archives belong to completed jobs, not incremental
	// cache hits. Keep their tasks in the plan so the journal
	// restores counters, hook state and skip propagation.
	for _, t := range tasks {
		o, ok := r.Original.Results[t.Package]
		if !ok || o.Result != "built" && o.Result != "inspected" && o.Result != "fetched" {
			continue
		}
		if !engine.SameTask(r.previous[t.Package].Task, t) {
			return fmt.Errorf("original package %s does not match current metadata", t.Package)
		}
		for _, name := range t.Archives() {
			rec := r.previous[name]
			if rec.Digest == "" {
				return fmt.Errorf("missing original package %s", name)
			}
			if ok, e := r.copyPackage(prior, rec); e != nil || !ok {
				return fmt.Errorf("cannot restore original package %s", name)
			}
			r.migration.Archives[name] = rec.Digest
		}
	}
	return nil
}

func (r *Repository) preserveUnqueued(prior string, tasks []engine.Task) error {
	if r.keepUnknown {
		if err := r.preserveUnknown(prior); err != nil {
			return err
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
			return e
		}
		if !ok {
			return fmt.Errorf("cannot preserve %s: checksum mismatch", pkg)
		}
		r.current[pkg] = v
	}
	return nil
}

func (r *Repository) eligible(t engine.Task, force map[string]bool) bool {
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
	for _, name := range t.Archives() {
		entry, has := r.previous[name]
		if !has || entry.Digest == "" {
			return false
		}
	}
	return true
}

func (r *Repository) stageGroup(prior string, t engine.Task, dry bool) (bool, error) {
	archives := t.Archives()
	if dry {
		if !cachedGroup(prior, t, r.previous) {
			return false, nil
		}
	} else {
		for i, name := range archives {
			ok, err := r.copyPackage(prior, r.previous[name])
			if !ok || err != nil {
				for _, copied := range archives[:i] {
					_ = os.Remove(filepath.Join(r.dir, "All", copied+".pkg"))
				}
				return false, err
			}
		}
	}
	for _, name := range archives {
		r.current[name] = r.previous[name]
	}
	return true, nil
}
