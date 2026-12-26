package freebsd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"

	"poudriere/internal/engine"
)

var originPattern = regexp.MustCompile(`^[A-Za-z0-9_+][-A-Za-z0-9_+.]*\/[A-Za-z0-9_+][-A-Za-z0-9_+.]*(@[-A-Za-z0-9_+.]+)?(~[a-z0-9_]+)?$`)

type Selection struct {
	SkipRecursive, Clean, CleanListed bool
	OnMove                            func(from, to string)
	DefaultAll                        bool
	Origins                           []string
	All, Test, Recursive, Testport    bool
	PrepareJobs                       int
}

func (p *Pool) Resolve(ctx context.Context, origins []string, test bool) (*engine.Graph, error) {
	return p.Plan(ctx, Selection{Origins: origins, Test: test, PrepareJobs: 1})
}

func (p *Pool) query(ctx context.Context, j, origin, variable string) ([]string, error) {
	var out bytes.Buffer
	err := p.make(ctx, j, origin, &out, os.Stderr, "-V", "${"+variable+"}")
	return strings.Fields(out.String()), err
}

func (p *Pool) expand(ctx context.Context, j string, s Selection, expanded map[string]bool) ([]string, error) {
	origins := s.Origins
	if s.All {
		trees := []tree{{target: "/usr/ports"}}
		if p.layout != nil {
			trees = p.layout.trees()
		}
		for _, t := range trees {
			list := func(path string) ([]string, error) {
				// Sparse overlays need not contain the category Makefiles.
				if t.source != "" && t.target != "/usr/ports" {
					dir := filepath.Join(t.source, path)
					if _, e := os.Stat(filepath.Join(dir, "Makefile")); os.IsNotExist(e) {
						entries, e := os.ReadDir(dir)
						if e != nil {
							return nil, e
						}
						var names []string
						for _, entry := range entries {
							if !entry.IsDir() || !originPattern.MatchString("cat/"+entry.Name()) {
								continue
							}
							if path == "" {
								if entry.Name() == "Mk" || entry.Name() == "Templates" || entry.Name() == "Tools" {
									continue
								}
							} else if _, e = os.Stat(filepath.Join(dir, entry.Name(), "Makefile")); e != nil {
								continue
							}
							names = append(names, entry.Name())
						}
						return names, nil
					}
				}
				var out bytes.Buffer
				err := p.makeAt(ctx, j, t.target, path, "", &out, os.Stderr, "-V", "${SUBDIR}")
				return strings.Fields(out.String()), err
			}
			cats, err := list("")
			if err != nil {
				return nil, err
			}
			for _, cat := range cats {
				if !originPattern.MatchString(cat + "/port") {
					return nil, fmt.Errorf("invalid port category %q", cat)
				}
				ports, err := list(cat)
				if err != nil {
					return nil, err
				}
				for _, port := range ports {
					origins = append(origins, cat+"/"+port+"@all")
				}
			}
		}
	}
	var roots []string
	for _, original := range origins {
		origin, err := p.moved(original)
		if err != nil {
			return nil, err
		}
		if origin != original && s.OnMove != nil {
			s.OnMove(original, origin)
		}
		base, sub, hasSub := strings.Cut(origin, "~")
		suffix := ""
		if hasSub {
			suffix = "~" + sub
		}
		path, all := strings.CutSuffix(base, "@all")
		if all || s.DefaultAll && !strings.Contains(origin, "@") {
			flavors, err := p.query(ctx, j, path, "FLAVORS")
			if err != nil {
				return nil, fmt.Errorf("listing flavors for %s: %w", path, err)
			}
			if len(flavors) > 0 {
				if expanded != nil {
					expanded[path] = true
				}
				for _, flavor := range flavors {
					roots = append(roots, path+"@"+flavor+suffix)
				}
				continue
			}
		}
		roots = append(roots, strings.TrimSuffix(path, "@-")+suffix)
	}
	return roots, nil
}

// Metadata queries are made in the selected jail. Resolve the graph a
// frontier at a time so that duplicate edges only cause one invocation,
// and make output order independent of which query wins the race.
func (p *Pool) Plan(ctx context.Context, s Selection) (*engine.Graph, error) {
	if p.layout != nil {
		p.layout.Query = true
		defer func() { p.layout.Query = false }()
	}
	if err := p.Hook.Call("gather_port_vars", 0, "start"); err != nil {
		return nil, err
	}
	cache := p.metadataCache(ctx)
	if cache != nil {
		defer cache.db.Close()
	}
	var tasks []engine.Task
	err := p.withPlanner(ctx, func(j string) error {
		expanded := make(map[string]bool)
		roots, err := p.expand(ctx, j, s, expanded)
		if err != nil {
			return err
		}
		selected := map[string]bool{}
		seen := map[string]bool{}
		requested := map[string]map[string]string{}
		aliases := map[string]string{}
		byPackage := map[string]int{}
		var pending []string
		requiredBy := map[string]string{}
		selectedSub := map[string]string{}
		enqueue := func(origin, why string) {
			base, sub, _ := strings.Cut(origin, "~")
			if requested[base] == nil {
				requested[base] = map[string]string{}
			}
			if requested[base][sub] == "" {
				requested[base][sub] = why
			}
			origin = base
			if !seen[origin] {
				seen[origin] = true
				requiredBy[origin] = why
				selectedSub[origin] = sub
				pending = append(pending, origin)
			}
		}
		for _, origin := range roots {
			base, _, _ := strings.Cut(origin, "~")
			selected[base] = true
			// bulk accepts originspecs on the command line but selects
			// the port. A dependency, or testport, may select an output.
			if !s.Testport {
				origin = base
			}
			enqueue(origin, "listed")
		}
		for len(pending) > 0 {
			batch := pending
			pending = nil
			found := make([]engine.Task, len(batch))
			errs := make([]error, len(batch))
			hits := make([]bool, len(batch))
			var group sync.WaitGroup
			workers := min(len(batch), max(1, s.PrepareJobs))
			for i := range workers {
				group.Go(func() {
					for k := i; k < len(batch); k += workers {
						if ctx.Err() != nil {
							return
						}
						found[k], hits[k] = cache.lookup(batch[k])
						if !hits[k] {
							found[k], errs[k] = p.metadata(ctx, j, batch[k])
						}
					}
				})
			}
			group.Wait()
			if err := ctx.Err(); err != nil {
				return err
			}
			for n, t := range found {
				if errs[n] != nil {
					return errs[n]
				}
				if cache != nil && !hits[n] {
					if err := cache.remember(t); err != nil {
						return err
					}
				}
				t.RequiredBy = requiredBy[t.Origin]
				base, _, flavored := strings.Cut(t.Origin, "@")
				t.OptionalFlavor = selected[t.Origin] && flavored && t.DefaultFlavor == "" && (s.All || s.DefaultAll || expanded[base])
				t.Subpackage = selectedSub[t.Origin]
				t.Test = s.Test && (s.Recursive || selected[t.Origin])
				aliases[t.Origin] = t.Package
				if i, ok := byPackage[t.Package]; ok {
					// Only the bare origin and its default flavor may alias.
					a, fa, _ := strings.Cut(tasks[i].Origin, "@")
					b, fb, _ := strings.Cut(t.Origin, "@")
					if a != b || fa != "" && fb != "" {
						return fmt.Errorf("%s and %s both provide %s", tasks[i].Origin, t.Origin, t.Package)
					}
					tasks[i].Test = tasks[i].Test || t.Test
					continue
				}
				byPackage[t.Package] = len(tasks)
				tasks = append(tasks, t)
				requester := t.Requester()
				for _, dep := range t.Deps {
					enqueue(dep, requester)
				}
			}
		}
		for _, event := range [][2]string{{"gather_port_vars", "stop"}, {"generate_queue", "start"}, {"compute_deps", "start"}} {
			if err := p.Hook.Call(event[0], 0, event[1]); err != nil {
				return err
			}
		}
		p.selected = nil
		for _, spec := range roots {
			base, _, _ := strings.Cut(spec, "~")
			if !slices.Contains(p.selected, aliases[base]) {
				p.selected = append(p.selected, aliases[base])
			}
		}
		outputs, err := splitOutputs(&tasks, aliases, byPackage, requested, s.Recursive)
		if err != nil {
			return err
		}
		for i, t := range tasks {
			tasks[i].ExpectedNames = nil
			tasks[i].Runtime = nil
			for _, spec := range t.Runtime {
				base, sub, has := strings.Cut(spec, "~")
				name := aliases[base]
				if has {
					name = outputs[name][sub].archive
				}
				if tasks[i].RuntimeOrigins == nil {
					tasks[i].RuntimeOrigins = map[string]string{}
				}
				tasks[i].RuntimeOrigins[name] = spec
				if !slices.Contains(tasks[i].Runtime, name) {
					tasks[i].Runtime = append(tasks[i].Runtime, name)
				}
			}
			slices.Sort(tasks[i].Runtime)
			tasks[i].Deps = nil
			for _, dep := range t.Deps {
				base, sub, hasSub := strings.Cut(dep, "~")
				if hasSub && aliases[base] == aliases[t.Origin] {
					continue
				}
				if expected := t.ExpectedNames[dep]; expected != "" {
					actual := tasks[byPackage[aliases[base]]]
					pkg := actual.Package
					if hasSub {
						pkg = outputs[aliases[base]][sub].archive
					}
					if dash := strings.LastIndexByte(pkg, '-'); dash > 0 && pkg[:dash] != expected && actual.Ignore == "" {
						return fmt.Errorf("%s dependency on %s has wrong PKGNAME of '%s' but should be '%s'; Is the dependency missing a @FLAVOR?", t.Origin, dep, expected, pkg[:dash])
					}
				}
				producer := aliases[base]
				if hasSub {
					producer = outputs[producer][sub].producer
				}
				tasks[i].Deps = append(tasks[i].Deps, producer)
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if cache != nil {
		if cache.key != p.metadataKey(ctx) {
			return nil, fmt.Errorf("ports metadata inputs changed while planning, retry the build")
		}
		if len(cache.entries) > 0 {
			if e := cache.save(); e != nil {
				return nil, e
			}
		}
	}
	g, err := engine.Plan(tasks)
	if err == nil {
		err = p.Hook.Call("compute_deps", 0, "stop")
	}
	if err == nil {
		err = p.Hook.Call("generate_queue", 0, "stop")
	}
	return g, err
}

type output struct {
	archive, producer string
}

// A port can be listed in its own right while a consumer asks for one
// subpackage. The shell queues both names. Give each named job exclusive
// ownership of its output, even though make package produces all of them
// inside each worker's private repository.
func splitOutputs(tasks *[]engine.Task, aliases map[string]string, byPackage map[string]int, requested map[string]map[string]string, recursive bool) (map[string]map[string]output, error) {
	groups := map[string]map[string]string{}
	for origin, subs := range requested {
		pkg := aliases[origin]
		if groups[pkg] == nil {
			groups[pkg] = map[string]string{}
		}
		for sub, reason := range subs {
			if sub != "" && (*tasks)[byPackage[pkg]].Subpackages[sub] == "" {
				return nil, fmt.Errorf("%s has no subpackage %s", origin, sub)
			}
			if prev := groups[pkg][sub]; prev == "" || reason == "listed" || prev != "listed" && reason < prev {
				groups[pkg][sub] = reason
			}
		}
	}
	outputs := map[string]map[string]output{}
	for i, task := range *tasks {
		if len(task.Subpackages) == 0 {
			continue
		}
		group := groups[task.Package]
		if reason, main := group[""]; main {
			task.Subpackage = ""
			task.RequiredBy = reason
		}
		outputs[task.Package] = map[string]output{}
		for _, sub := range slices.Sorted(maps.Keys(task.Subpackages)) {
			archive := task.Subpackages[sub]
			producer := task.Package
			if reason, ok := group[sub]; ok && sub != task.Subpackage {
				child := task
				child.Package, child.Subpackage, child.RequiredBy = archive, sub, reason
				child.Subpackages = nil
				child.Test = task.Test && (recursive || reason == "listed")
				*tasks = append(*tasks, child)
				delete(task.Subpackages, sub)
				producer = archive
			}
			outputs[task.Package][sub] = output{archive, producer}
		}
		(*tasks)[i] = task
	}
	return outputs, nil
}

func (p *Pool) metadata(ctx context.Context, j, origin string) (engine.Task, error) {
	var t engine.Task
	if !originPattern.MatchString(origin) {
		return t, fmt.Errorf("unsupported origin %q", origin)
	}
	var out bytes.Buffer
	// The ports framework includes TEST_DEPENDS in _UNIFIED_DEPENDS.
	// Poudriere excludes these when preparing a package build. Old trees
	// predate the subpackage-aware *_ALL variables.
	var dependencies []string
	for _, kind := range []string{"PKG", "EXTRACT", "PATCH", "FETCH", "BUILD", "LIB", "RUN"} {
		dependencies = append(dependencies, "${"+kind+"_DEPENDS_ALL:U${"+kind+"_DEPENDS}}")
	}
	args := []string{"-V", "${PKGNAME}", "-V", strings.Join(dependencies, " "), "-V", "${IGNORE}"}
	if p.layout != nil {
		args = append(args, "-V", "${OSVERSION} ${ARCH} ${SELECTED_OPTIONS} : ${DESELECTED_OPTIONS}", "-V", "${DIST_SUBDIR}", "-V", "${ALLFILES}", "-V", "${SUBPACKAGES:@sp@${sp}=${PKGNAME.${sp}}@}", "-V", "${RESTRICTED}", "-V", "${FLAVORS}", "-V", "${FLAVOR}", "-V", "${PREFIX}", "-V", "${SELECTED_OPTIONS}", "-V", "${DESELECTED_OPTIONS}", "-V", "${LIB_DEPENDS_ALL:U${LIB_DEPENDS}} ${RUN_DEPENDS_ALL:U${RUN_DEPENDS}}", "-V", "${NEED_ROOT}")
	}
	if err := p.make(ctx, j, origin, &out, os.Stderr, args...); err != nil {
		return t, fmt.Errorf("reading %s: %w", origin, err)
	}
	fields := strings.Split(strings.TrimSuffix(out.String(), "\n"), "\n")
	if len(fields) != len(args)/2 || fields[0] == "" {
		return t, fmt.Errorf("unexpected port metadata for %s", origin)
	}
	t = engine.Task{Package: fields[0], Origin: origin, Ignore: fields[2]}
	if p.layout != nil {
		for _, pair := range strings.Fields(fields[6]) {
			key, pkg, found := strings.Cut(pair, "=")
			if !found || !ValidOrigin("cat/port~"+key) || pkg == "" {
				return t, fmt.Errorf("invalid subpackage metadata for %s: %q", origin, pair)
			}
			if t.Subpackages == nil {
				t.Subpackages = map[string]string{}
			}
			t.Subpackages[key] = pkg
		}
		t.NeedRoot = fields[14] != ""
		t.Restricted = fields[7] != ""
		t.Prefix = fields[10]
		for _, key := range strings.Fields(fields[11]) {
			t.Options = append(t.Options, key+"=on")
		}
		for _, key := range strings.Fields(fields[12]) {
			t.Options = append(t.Options, key+"=off")
		}
		slices.Sort(t.Options)
		base, _, _ := strings.Cut(origin, "@")
		flavors := strings.Fields(fields[8])
		if len(flavors) > 0 && fields[9] == flavors[0] && ValidOrigin(base+"@"+fields[9]) {
			t.DefaultFlavor = fields[9]
		}
		if t.Ignore == "" {
			for _, spec := range p.layout.Settings.Blacklist {
				if spec == base || len(flavors) > 0 && (spec == base+"@all" || spec == base+"@"+fields[9] || fields[9] == flavors[0] && spec == base+"@-") {
					t.Ignore = "Blacklisted"
					break
				}
			}
		}
		if _, flavor, ok := strings.Cut(origin, "@"); ok && !slices.Contains(strings.Fields(fields[8]), flavor) {
			return t, fmt.Errorf("unknown flavor %q for %s (available: %s)", flavor, origin, fields[8])
		}
		for _, file := range strings.Fields(fields[5]) {
			path := file
			if fields[4] != "" {
				path = strings.TrimSuffix(fields[4], "/") + "/" + file
			}
			if !slices.Contains(t.Distfiles, path) {
				t.Distfiles = append(t.Distfiles, path)
			}
		}
		h := sha256.New()
		// Hash resolved metadata. A change to another port's make.conf
		// options must not evict every archive in the repository.
		if c := p.layout.Settings; c.NoForcePackage || c.NoPackageBuilding {
			fmt.Fprintf(h, "\x00no-force=%t no-building=%t", c.NoForcePackage, c.NoPackageBuilding)
		}
		if !p.layout.Settings.CheckOptions {
			fields[3] = strings.Join(strings.Fields(fields[3])[:min(2, len(strings.Fields(fields[3])))], " ")
		}
		fmt.Fprintf(h, "\x00%s\x00%s", fields[3], fields[9])
		t.Inputs = fmt.Sprintf("%x", h.Sum(nil))
	}
	if t.Ignore != "" {
		return t, nil
	}
	for _, item := range strings.Fields(fields[1]) {
		spec := strings.SplitN(item, ":", 3)
		if len(spec) < 2 {
			return t, fmt.Errorf("invalid dependency %q", item)
		}
		dep := strings.TrimSuffix(strings.TrimPrefix(spec[1], "/usr/ports/"), "@-")
		dep, err := p.moved(dep)
		if err != nil {
			return t, err
		}
		if p.layout != nil && slices.Contains(strings.Fields(fields[13]), item) {
			t.Runtime = append(t.Runtime, dep)
		}
		if p.layout != nil && p.layout.Settings.FatalPkgDeps && strings.ContainsAny(spec[0], "<=>") {

			if t.ExpectedNames == nil {
				t.ExpectedNames = map[string]string{}
			}
			t.ExpectedNames[dep] = spec[0][:strings.IndexAny(spec[0], "<=>")]
		}
		if !slices.Contains(t.Deps, dep) {
			t.Deps = append(t.Deps, dep)
		}
	}
	return t, nil
}
func ValidOrigin(spec string) bool { return originPattern.MatchString(spec) }
