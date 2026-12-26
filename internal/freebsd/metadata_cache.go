package freebsd

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"

	"poudriere/internal/engine"
	"poudriere/internal/storage"
)

// Cache only the output of a metadata query, before origin selection,
// subpackage splitting and dependency resolution mutate the task.
type metadataCache struct {
	db                        *storage.DB
	key                       string
	entries                   []engine.Task
	arch, osversion, revision string
}

func (c *metadataCache) remember(t engine.Task) error {
	t.Deps = slices.Clone(t.Deps)
	t.Runtime = slices.Clone(t.Runtime)
	t.Distfiles = slices.Clone(t.Distfiles)
	t.Options = slices.Clone(t.Options)
	t.ExpectedNames = maps.Clone(t.ExpectedNames)
	t.Subpackages = maps.Clone(t.Subpackages)
	c.entries = append(c.entries, t)
	return nil
}

// A host can opt in for reproducible metadata. Hooks, a dirty checkout,
// unknown inputs or a changing tree always force live queries.
func (p *Pool) metadataKey(ctx context.Context) string { return p.cacheContext(ctx, nil) }
func (p *Pool) cacheContext(ctx context.Context, info *metadataCache) string {
	l := p.layout
	if l == nil || !l.Settings.MetadataCache || l.Settings.Data == "" || l.Settings.GitCommand == "" || l.JailVersion == "" ||
		p.hasHook("jail", "gather_port_vars", "compute_deps", "generate_queue") {
		return ""
	}
	c := l.Settings
	h := sha256.New()
	add := func(v any) {
		b, _ := json.Marshal(v)
		h.Write(b)
		h.Write([]byte{0})
	}
	add("ports-query-v1")
	for _, v := range []any{
		l.Base, l.Arch, l.JailVersion, l.RelDate, l.Release, l.portMakeConf(), l.Moved,
		p.OriginalOnly, p.TryBroken, p.buildUser, c.Blacklist, c.NoPackageBuilding,
		c.NoForcePackage, c.CheckOptions, c.FatalPkgDeps, c.CacheDir, c.CacheStatic, c.CachePrefix,
	} {
		add(v)
	}
	for _, tr := range l.trees() {
		git := func(args ...string) (string, error) {
			cmd := exec.CommandContext(ctx, c.GitCommand, append([]string{"-C", tr.source}, args...)...)
			cmd.Env = []string{"PATH=/bin:/usr/bin:/usr/local/bin", "GIT_OPTIONAL_LOCKS=0"}
			b, e := cmd.Output()
			return strings.TrimSpace(string(b)), e
		}
		if _, err := os.Lstat(filepath.Join(tr.source, ".git")); err != nil {
			return ""
		}
		rev, err := git("rev-parse", "--verify", "HEAD")
		if err != nil || rev == "" {
			return ""
		}
		dirty, err := git("status", "--porcelain", "--ignored", "--untracked-files=normal", "--ignore-submodules=none")
		if err != nil || dirty != "" {
			return ""
		}
		add(tr.source)
		add(tr.target)
		add(rev)
		if info != nil {
			info.revision = rev
		}
	}
	if l.Options != "" {
		err := filepath.WalkDir(l.Options, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				return fs.ErrInvalid
			}
			data, e := os.ReadFile(path)
			if e != nil {
				return e
			}
			add(strings.TrimPrefix(path, l.Options))
			add(data)
			return nil
		})
		if err != nil {
			return ""
		}
	}
	return fmt.Sprintf("%x", h.Sum(nil))
}

func (p *Pool) metadataCache(ctx context.Context) *metadataCache {
	c := &metadataCache{}
	key := p.cacheContext(ctx, c)
	if key == "" {
		return nil
	}
	db, err := storage.Open(filepath.Join(p.layout.Settings.Data, "logs", "bulk"), p.Selectors.Master(), true)
	if err != nil {
		return nil
	}
	c.db, c.key, c.arch, c.osversion = db, key, p.layout.Arch, p.layout.RelDate
	return c
}

func (c *metadataCache) lookup(origin string) (engine.Task, bool) {
	var task engine.Task
	if c == nil {
		return task, false
	}
	task.Origin = origin
	err := c.db.QueryRow(`SELECT pkgname,inputs,default_flavor,prefix,ignore_reason,need_root,restricted FROM port_metadata WHERE context=? AND origin=?`, c.key, origin).Scan(&task.Package, &task.Inputs, &task.DefaultFlavor, &task.Prefix, &task.Ignore, &task.NeedRoot, &task.Restricted)
	if err != nil || task.Package == "" {
		return engine.Task{}, false
	}
	rows, err := c.db.Query("SELECT kind,name,value FROM port_metadata_items WHERE context=? AND origin=? ORDER BY kind,ordinal", c.key, origin)
	if err != nil {
		return engine.Task{}, false
	}
	defer rows.Close()
	for rows.Next() {
		var kind, k, v string
		if rows.Scan(&kind, &k, &v) != nil {
			return engine.Task{}, false
		}
		switch kind {
		case "build":
			task.Deps = append(task.Deps, k)
		case "run":
			task.Runtime = append(task.Runtime, k)
		case "option":
			task.Options = append(task.Options, k)
		case "distfile":
			task.Distfiles = append(task.Distfiles, k)
		case "expected":
			if task.ExpectedNames == nil {
				task.ExpectedNames = map[string]string{}
			}
			task.ExpectedNames[k] = v
		case "subpackage":
			if task.Subpackages == nil {
				task.Subpackages = map[string]string{}
			}
			task.Subpackages[k] = v
		default:
			return engine.Task{}, false
		}
	}
	return task, rows.Err() == nil
}

func (c *metadataCache) save() error {
	return c.db.Update(func(tx *sql.Tx) error {
		if _, err := tx.Exec("DELETE FROM port_metadata WHERE context<>?", c.key); err != nil {
			return err
		}
		parent, err := tx.Prepare(`INSERT OR REPLACE INTO port_metadata(context,origin,pkgname,inputs,version,flavor,updated_at,architecture,osversion,revision,options_hash,default_flavor,prefix,ignore_reason,need_root,restricted)
 VALUES(?,?,?,?,?,?,unixepoch(),?,?,?,?,?,?,?,?,?)`)
		if err != nil {
			return err
		}
		defer parent.Close()
		item, err := tx.Prepare("INSERT INTO port_metadata_items VALUES(?,?,?,?,?,?)")
		if err != nil {
			return err
		}
		defer item.Close()
		for _, t := range c.entries {
			_, flavor, _ := strings.Cut(t.Origin, "@")
			o := fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(t.Options, "\x00"))))
			if _, err = parent.Exec(c.key, t.Origin, t.Package, t.Inputs, storage.Version(t.Package), flavor, c.arch, c.osversion, c.revision, o, t.DefaultFlavor, t.Prefix, t.Ignore, t.NeedRoot, t.Restricted); err != nil {
				return err
			}
			for kind, list := range map[string][]string{"build": t.Deps, "run": t.Runtime, "distfile": t.Distfiles, "option": t.Options} {
				for i, val := range list {
					if _, err = item.Exec(c.key, t.Origin, kind, i, val, ""); err != nil {
						return err
					}
				}
			}
			for kind, m := range map[string]map[string]string{"subpackage": t.Subpackages, "expected": t.ExpectedNames} {
				for i, key := range slices.Sorted(maps.Keys(m)) {
					if _, err = item.Exec(c.key, t.Origin, kind, i, key, m[key]); err != nil {
						return err
					}
				}
			}
		}
		return nil
	})
}

// Snapshot the effective ports inputs, without storing make.conf or any
// credentials. Changes to reporting, scheduling and worker counts are benign.
func (p *Pool) BuildInputs(s Selection) (storage.Inputs, error) {
	in := storage.Inputs{Requested: slices.Clone(s.Origins), All: s.All}
	l := p.layout
	if l == nil {
		return in, nil
	}
	c := l.Settings
	in.JailVersion, in.Architecture, in.JailPath, in.PortsPath = l.JailVersion, l.Arch, l.Base, l.Ports
	in.JailMethod, _ = readMarker(filepath.Join(c.Registry, "jails", p.Selectors.Jail), "method")
	in.TreeMethod, _ = readMarker(filepath.Join(c.Registry, "ports", p.Selectors.Tree), "method")
	h := sha256.New()
	enc := json.NewEncoder(h)
	if err := enc.Encode([]any{l.portMakeConf(), l.Moved, l.Release, l.RelDate, p.buildUser, p.OriginalOnly, p.TryBroken, p.CustomPrefix, s.Test, s.Recursive, s.Testport, s.DefaultAll, c.Blacklist, c.CheckDeps, c.CheckOptions, c.Versionless, c.NoForcePackage, c.NoPackageBuilding, c.FlatRepo, c.Restricted}); err != nil {
		return in, err
	}
	for _, tr := range l.trees() {
		if err := enc.Encode([]string{tr.source, tr.target}); err != nil {
			return in, err
		}
	}
	if l.Options != "" {
		err := filepath.WalkDir(l.Options, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if d.IsDir() {
				return nil
			}
			if !d.Type().IsRegular() {
				return enc.Encode([]string{path, d.Type().String()})
			}
			b, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			return enc.Encode([]any{strings.TrimPrefix(path, l.Options), b})
		})
		if err != nil {
			return in, err
		}
	}
	in.Environment = fmt.Sprintf("%x", h.Sum(nil))
	// Keep credentials and raw settings out of state. A retry may change
	// worker counts, timeouts and reporting without mixing package policy.
	h.Reset()
	if err := enc.Encode([]any{
		"policy-v1", s.SkipRecursive, s.Clean, s.CleanListed, c.Force,
		c.DeleteUnqueued, c.KeepUnknown, c.KeepOrphanedDeps, c.OrphanIgnore,
		c.FetchBranch, c.FetchURL, c.FetchBlacklist, c.Whitelist, c.NonReproducible,
		p.KeepGoing, c.Portlint, c.FatalPkgDeps, c.DirtyCheck,
		c.JailParams, c.JailNetParams, c.DenyNetwork, c.UnrestrictedNetwork,
		c.ProcFS, c.FdescFS, c.Linux, c.NullfsPaths, c.Immutable,
		l.Interpreter, l.Interpreter32, l.NoCache, c.CacheDir, c.CacheStatic, c.CachePrefix,
		p.Limits.User, p.Limits.Group, p.Limits.UID, p.Limits.GID, p.Limits.Network,
		p.Limits.AllowJobs, p.Limits.JobPackages,
	}); err != nil {
		return in, err
	}
	in.Policy = fmt.Sprintf("%x", h.Sum(nil))
	return in, nil
}
