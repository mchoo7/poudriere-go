package freebsd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"slices"
	"strings"

	"poudriere/internal/build"
	"poudriere/internal/engine"
	"poudriere/internal/ucl"
)

// Read a repository that predates our build records. Never run an archive's
// pkg-static on the host, extract its files, or treat manifest text as code.
type manifest struct {
	libraryInfo
	Name, Version, Origin, Prefix, ABI, Arch string
	Options                                  map[string]string
	Deps                                     map[string]struct{ Version, Origin string }
	Annotations                              map[string]string
}

type manifestBuffer struct{ bytes.Buffer }

func (b *manifestBuffer) Write(data []byte) (int, error) {
	if b.Len()+len(data) > 4<<20 {
		return 0, errors.New("package manifest too large")
	}
	return b.Buffer.Write(data)
}

func (p *Pool) importManifests(ctx context.Context, prior string, records map[string]record, unknown []string) error {
	worker, l := *p, *p.layout
	worker.layout = &l
	l.Packages, l.Query, l.Network = prior, true, false
	return worker.withJail(ctx, 1, func(j string) error {
		for _, pkg := range unknown {
			if err := ctx.Err(); err != nil {
				return err
			}
			rec := records[pkg]
			m, ok := worker.readManifest(ctx, j, pkg, rec.suffix())
			if !ok {
				continue // opaque archives may be preserved but never reused
			}
			rec.Libraries = &m.libraryInfo
			rec.Versionless = m.versionless(rec.Versionless)
			if rec.Task.Origin != "" {
				records[pkg] = rec
				continue
			}
			rec.Task.Origin, rec.Task.Prefix = m.Origin, m.Prefix
			rec.ABI = m.ABI
			rec.Flavor = m.Annotations["flavor"]
			for name, opt := range m.Options {
				rec.Task.Options = append(rec.Task.Options, name+"="+opt)
			}
			if len(m.Deps) > 0 {
				rec.Task.RuntimeOrigins = make(map[string]string)
			}
			for name, d := range m.Deps {
				key := name + "-" + d.Version
				rec.Task.Deps = append(rec.Task.Deps, key)
				rec.Task.RuntimeOrigins[key] = d.Origin
			}
			slices.Sort(rec.Task.Options)
			slices.Sort(rec.Task.Deps)
			rec.Task.Runtime = slices.Clone(rec.Task.Deps)
			records[pkg] = rec
		}
		return ctx.Err()
	})
}

func (p *Pool) readManifest(ctx context.Context, j, pkg, ext string) (manifest, bool) {
	// Older archives may only have a full manifest. Never use it to override
	// conflicting or invalid metadata in a present compact manifest.
	for _, member := range []string{"+COMPACT_MANIFEST", "+MANIFEST"} {
		var buf manifestBuffer
		out := struct{ io.Writer }{&buf} // enforce the cap even with io.Copy
		err := p.cmd(ctx, out, io.Discard, jexec, j, "/usr/bin/tar", "-xOf", "/packages/All/"+pkg+ext, member)
		if err != nil {
			if ctx.Err() != nil || buf.Len() > 0 {
				return manifest{}, false
			}
			continue
		}
		return decodeManifest(ctx, pkg, buf.Bytes())
	}
	return manifest{}, false
}

func decodeManifest(ctx context.Context, pkg string, data []byte) (manifest, bool) {
	var m manifest
	data, err := ucl.PackageManifest(ctx, data)
	if err != nil || json.Unmarshal(data, &m) != nil {
		return manifest{}, false
	}
	if m.ABI == "" {
		m.ABI = legacyABI(m.Arch)
	}
	return m, m.valid(pkg)
}

// Accept old pkg ABI spellings only where the machine mapping is unambiguous.
func legacyABI(arch string) string {
	osname, rest, _ := strings.Cut(arch, ":")
	major, cpu, _ := strings.Cut(rest, ":")
	if !strings.EqualFold(osname, "freebsd") || major == "" || strings.Trim(major, "0123456789") != "" {
		return ""
	}
	switch cpu {
	case "x86:64":
		cpu = "amd64"
	case "x86:32":
		cpu = "i386"
	case "aarch64:64":
		cpu = "aarch64"
	case "*", "amd64", "i386", "aarch64":
	default:
		return ""
	}
	return "FreeBSD:" + major + ":" + cpu
}

func (m manifest) valid(pkg string) bool {
	if m.Name+"-"+m.Version != pkg || !ValidOrigin(m.Origin) || m.Prefix == "" || m.ABI == "" {
		return false
	}
	for name, d := range m.Deps {
		if !build.Valid(name + "-" + d.Version) {
			return false
		}
	}
	return true
}

// Imported records have no input hash. Associate them with the current
// plan only when all outputs and their installed dependencies agree.
func (r *Repository) adopt(t engine.Task) {
	origin, flavor, _ := strings.Cut(t.Origin, "@")
	var deps []string
	archives := t.Archives()
	for _, pkg := range archives {
		rec, ok := r.previous[pkg]
		if !ok || rec.Task.Inputs != "" || rec.Task.Origin != origin || rec.Task.Prefix != t.Prefix || rec.Digest == "" || rec.Flavor != "" && flavor != "" && rec.Flavor != flavor {
			return
		}
		if r.abi == "" || rec.ABI != r.abi && rec.ABI != r.abi[:strings.LastIndexByte(r.abi, ':')+1]+"*" {
			return
		}
		if r.checkOptions && !slices.Equal(rec.Task.Options, t.Options) {
			return
		}
		if rec.Versionless && r.checks == nil {
			return
		}
		for _, stored := range rec.Task.Runtime {
			dep := stored
			if rec.Versionless && (strings.HasSuffix(dep, "-") || strings.HasSuffix(dep, "-(null)")) {
				for _, name := range append(slices.Clone(t.Runtime), archives...) {
					if packageBase(name) == packageBase(dep) {
						dep = name
						break
					}
				}
			}
			if !slices.Contains(archives, dep) {
				// pkg's manifest stores dependency origins without a flavor.
				// The original checks a flavored dependency by package name
				// and requires an exact origin for an unflavored dependency.
				spec := t.RuntimeOrigins[dep]
				if r.CheckDeps && !strings.Contains(spec, "@") && spec != "" && spec != rec.Task.RuntimeOrigins[stored] {
					return
				}
				deps = append(deps, dep)
			}
		}
	}
	// pkg may record a library in shlibs_required without listing a
	// corresponding package. Recover only declared runtime providers
	// whose manifest actually exports that SONAME.
	if r.checks != nil {
		for _, dep := range t.Runtime {
			provider := r.previous[dep].Libraries
			if provider == nil || slices.Contains(deps, dep) {
				continue
			}
			for _, name := range archives {
				meta := r.previous[name].Libraries
				if meta != nil && slices.ContainsFunc(meta.Requires, func(lib string) bool { return !r.checks.base[lib] && slices.Contains(provider.Provides, lib) }) {
					deps = append(deps, dep)
					break
				}
			}
		}
	}
	slices.Sort(deps)
	if r.CheckDeps && !slices.Equal(slices.Compact(deps), t.Runtime) {
		return
	}
	for _, pkg := range archives {
		rec := r.previous[pkg]
		rec.Task = t
		rec.Task.Package = pkg
		r.previous[pkg] = rec
	}
}

// Library-only dependencies can be absent from the compact manifest.
func (m manifest) versionless(fallback bool) bool {
	if len(m.Deps) == 0 {
		return fallback
	}
	for _, d := range m.Deps {
		if d.Version == "" || d.Version == "(null)" {
			return true
		}
	}
	return false
}

func (p *Pool) captureManifests(ctx context.Context, jail string, t engine.Task) {
	if p.outputs == nil || p.outputs.manifests == nil || p.Testport && t.Test || t.Prefix == "" {
		return
	}
	for _, pkg := range t.Archives() {
		if m, ok := p.readManifest(ctx, jail, pkg, ".pkg"); ok {
			p.outputs.manifests.Store(pkg, m)
		}
	}
}
