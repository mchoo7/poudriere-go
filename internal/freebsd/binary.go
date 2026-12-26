package freebsd

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"slices"
	"strings"

	"poudriere/internal/config"
	"poudriere/internal/engine"
)

func (p *Pool) canFetch(t engine.Task) bool {
	c := p.layout.Settings
	return !c.DenyNetwork && c.FetchBranch != "" && !t.Test && !t.Restricted && !pkgName.MatchString(t.Package+".pkg") && matchesBase(c.Whitelist, t.Package) && !matchesBase(c.FetchBlacklist, t.Package) && !matchesBase(c.Force, t.Package)
}

func fetchConfig(c config.Settings) ([]byte, error) {
	site := c.FetchBranch
	official := !strings.Contains(site, ":") && c.FetchURL == ""
	if !strings.Contains(site, ":") {
		base := c.FetchURL
		if base == "" {
			base = "pkg+https://pkg.FreeBSD.org/${ABI}"
		}
		site = strings.TrimSuffix(base, "/") + "/" + site
	}
	u, e := url.Parse(site)
	if e != nil || u.Host == "" || u.Scheme != "https" && u.Scheme != "pkg+https" && u.Scheme != "http" && u.Scheme != "pkg+http" {
		return nil, fmt.Errorf("invalid package repository URL")
	}
	repo := map[string]any{"url": site, "enabled": true}
	if strings.HasPrefix(site, "pkg+") {
		repo["mirror_type"] = "srv"
	}
	if official {
		repo["signature_type"] = "fingerprints"
		repo["fingerprints"] = "/usr/share/keys/pkg"
	}
	return json.Marshal(map[string]any{"Poudriere": repo})
}

// A remote repository gets its own network-enabled jail. Only copy archives
// back after pkg verifies the remote catalogue, the checksum and our
// selection criteria. A mismatch falls back to a source build.
func (p *Pool) remotePackage(ctx context.Context, id int, t engine.Task, out io.Writer) error {
	w := *p
	l := *p.layout
	w.layout = &l
	data, err := fetchConfig(l.Settings)
	if err != nil {
		return err
	}
	l.RemoteConfig = data
	l.Task = &t
	l.Network = true
	return w.withJail(ctx, id, func(name string) error {
		if e := w.bootstrap(ctx, name, out); e != nil {
			return e
		}
		args := []string{name, "/usr/local/sbin/pkg-static", "-o", "REPOS_DIR=/tmp/repos", "fetch", "-y", "-o", "/packages"}
		if e := w.cmd(ctx, out, out, jexec, append(args, t.Archives()...)...); e != nil {
			return e
		}
		for _, pkg := range t.Archives() {
			query := func(format string) (string, error) {
				var buf bytes.Buffer
				e := w.cmd(ctx, &buf, out, jexec, name, "/usr/local/sbin/pkg-static", "query", "-F", "/packages/All/"+pkg+".pkg", format)
				return strings.TrimSpace(buf.String()), e
			}
			origin, _, _ := strings.Cut(t.Origin, "@")
			info, e := query("%n-%v %o %p")
			if e != nil || info != strings.TrimSpace(pkg+" "+origin+" "+t.Prefix) {
				return fmt.Errorf("identity or prefix mismatch for %s", pkg)
			}
			if l.Settings.CheckOptions {
				opts, e := query("%Ok=%Ov")
				values := strings.Fields(opts)
				slices.Sort(values)
				if e != nil || !slices.Equal(values, t.Options) {
					return fmt.Errorf("option mismatch for %s", pkg)
				}
			}
			if l.Settings.CheckDeps {
				deps, e := query("%dn-%dv")
				values := strings.Fields(deps)
				slices.Sort(values)
				if e != nil || !slices.Equal(values, t.Runtime) {
					return fmt.Errorf("dependency mismatch for %s", pkg)
				}
			}
		}
		w.captureManifests(ctx, name, t)
		return nil
	})
}
