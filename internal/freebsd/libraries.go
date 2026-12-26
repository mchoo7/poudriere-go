package freebsd

import (
	"context"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"

	"poudriere/internal/engine"
)

// These are the shared objects recorded by pkg, not the LIB_DEPENDS
// declarations. A consumer can link a library pulled in via RUN_DEPENDS.
type libraryInfo struct {
	Requires []string `json:"shlibs_required,omitempty"`
	Provides []string `json:"shlibs_provided,omitempty"`
}

// Workers share a concurrent cache of providers. Each writes only the outputs
// owned by its task and sees its dependencies after their jobs finish.
type libraryChecks struct {
	providers sync.Map // full package name -> []string in this generation
	runtime   map[string][]string
	base      map[string]bool
	ignore    []string
	pending   map[string]bool
	prior     string
	records   map[string]record
}

func baseLibraries(path string) map[string]bool {
	result := map[string]bool{}
	root, err := os.OpenRoot(path)
	if err != nil {
		return result
	}
	defer root.Close()
	for _, dir := range []string{"lib", "usr/lib"} {
		d, err := root.Open(dir)
		if err != nil {
			continue
		}
		files, _ := d.ReadDir(-1)
		d.Close()
		for _, entry := range files {
			name := entry.Name()
			if entry.Type().IsRegular() && strings.HasPrefix(name, "lib") && strings.Contains(name, ".so") {
				result[name] = true
			}
		}
	}
	return result
}

func packageBase(name string) string {
	if i := strings.LastIndexByte(name, '-'); i > 0 {
		return name[:i]
	}
	return name
}

// A versionless dependency still has to refer to the same package base,
// origin and flavor. In particular, never drop a newly added dependency.
func alignDependencies(prev *engine.Task, next engine.Task) bool {
	same := func(a, b []string) bool {
		if len(a) != len(b) {
			return false
		}
		bases := func(names []string) []string {
			out := make([]string, len(names))
			for i, name := range names {
				out[i] = packageBase(name)
			}
			slices.Sort(out)
			return out
		}
		return slices.Equal(bases(a), bases(b))
	}
	if !same(prev.Runtime, next.Runtime) || !same(prev.Deps, next.Deps) {
		return false
	}
	origins := map[string]string{}
	for key, origin := range prev.RuntimeOrigins {
		origins[packageBase(key)] = origin
	}
	for key, origin := range next.RuntimeOrigins {
		if origins[packageBase(key)] != origin {
			return false
		}
	}
	prev.Deps, prev.Runtime, prev.RuntimeOrigins = next.Deps, next.Runtime, next.RuntimeOrigins
	return true
}

var sonameVersion = regexp.MustCompile(`\.so\.[0-9]+(\.[0-9]+){0,2}$`)

func (c *libraryChecks) missing(pkg string, required []string, provided map[string]bool) string {
	for _, lib := range required {
		if c.base[lib] || provided[lib] {
			continue
		}
		// The ignore list applies only to undeclared libraries. A provider
		// with a different SONAME always requires a rebuild.
		if matchesBase(c.ignore, pkg) {
			stem, _, _ := strings.Cut(lib, ".so")
			for name := range provided {
				if version := sonameVersion.FindString(name); version != "" && strings.TrimSuffix(name, version) == stem {
					return lib
				}
			}
			continue
		}
		return lib
	}
	return ""
}

// Wait for the scheduler to release this consumer, then walk the actual
// runtime closure in the staged repository (including rebuilt providers).
// Keep the prior archive out of All until it passes all checks.
func (p *Pool) inspectLibraries(ctx context.Context, id int, t engine.Task, out io.Writer) error {
	c := p.checks
	provided := map[string]bool{}
	archives := t.Archives()
	for _, pkg := range archives {
		rec := c.records[pkg]
		if rec.Libraries == nil || rec.Digest == "" {
			return nil
		}
		for _, lib := range rec.Libraries.Provides {
			provided[lib] = true
		}
	}
	// pkg can omit a LIB_DEPENDS entry even when the binary links
	// against it. Follow the planned run edges, including subpackages.
	visited := map[string]bool{}
	var missing []string
	todo := slices.Clone(c.runtime[t.Package])
	for len(todo) > 0 {
		name := todo[0]
		todo = todo[1:]
		if visited[name] || slices.Contains(archives, name) {
			continue
		}
		visited[name] = true
		todo = append(todo, c.runtime[name]...)
		if libs, ok := c.providers.Load(name); ok {
			for _, lib := range libs.([]string) {
				provided[lib] = true
			}
		} else {
			missing = append(missing, name)
		}
	}
	if len(missing) > 0 {
		worker, l := *p, *p.layout
		l.Query, l.Network = true, false
		worker.layout = &l
		complete := true
		err := worker.withJail(ctx, id, func(j string) error {
			for _, name := range missing {
				m, ok := worker.readManifest(ctx, j, name, ".pkg")
				if !ok {
					complete = false
					return ctx.Err()
				}
				c.providers.Store(name, m.Provides)
				for _, lib := range m.Provides {
					provided[lib] = true
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
		if !complete {
			return nil
		}
	}
	for _, pkg := range archives {
		if lib := c.missing(pkg, c.records[pkg].Libraries.Requires, provided); lib != "" {
			fmt.Fprintf(out, "Rebuilding %s because a dependency no longer provides %s\n", pkg, lib)
			return nil
		}
	}
	repo := Repository{dir: p.layout.Packages}
	for _, pkg := range archives {
		ok, err := repo.copyPackage(c.prior, c.records[pkg])
		if err != nil || !ok {
			for _, copied := range archives {
				if copied == pkg {
					break
				}
				_ = os.Remove(repo.dir + "/All/" + copied + ".pkg")
			}
			if err != nil {
				return fmt.Errorf("%w: %w", engine.ErrBuilder, err)
			}
			return nil
		}
	}
	fmt.Fprintln(out, "No rebuild needed for shlib chase")
	return engine.ErrInspected
}
