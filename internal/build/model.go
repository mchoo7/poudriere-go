// Package build reads the on-disk Poudriere build protocol. Keep the original
// string-valued fields for consumers of .data.json and .data.mini.json.
package build

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Summary struct {
	Master   string            `json:"mastername"`
	Name     string            `json:"buildname"`
	Jail     string            `json:"jailname,omitempty"`
	Tree     string            `json:"ptname,omitempty"`
	Set      string            `json:"setname"`
	Status   string            `json:"status,omitempty"`
	Started  string            `json:"started,omitempty"`
	Ended    string            `json:"ended,omitempty"`
	GitHash  string            `json:"git_hash,omitempty"`
	GitDirty string            `json:"git_dirty,omitempty"`
	Overlays string            `json:"overlays,omitempty"`
	SVN      string            `json:"svn_url,omitempty"`
	Stats    map[string]string `json:"stats"`
}

type Build struct {
	Summary
	Snap    map[string]string `json:"snap,omitempty"`
	Jobs    []Job             `json:"jobs,omitempty"`
	Ports   map[string][]Port `json:"ports"`
	Skipped map[string]int    `json:"skipped"`
}

type Job struct {
	ID      string `json:"id"`
	Status  string `json:"status"`
	Origin  string `json:"origin,omitempty"`
	Flavor  string `json:"flavor,omitempty"`
	Package string `json:"pkgname,omitempty"`
	Started string `json:"started,omitempty"`
	Elapsed string `json:"elapsed,omitempty"`
}

type Port struct {
	Package string `json:"pkgname"`
	Origin  string `json:"origin,omitempty"`
	Flavor  string `json:"flavor,omitempty"`
	Phase   string `json:"phase,omitempty"`
	Error   string `json:"errortype,omitempty"`
	Elapsed string `json:"elapsed,omitempty"`
	Reason  string `json:"reason,omitempty"`
	Depends string `json:"depends,omitempty"`
	Status  string `json:"status,omitempty"`
}

func (p Port) Detail() string {
	switch {
	case p.Phase != "":
		return strings.TrimSpace(p.Phase + " " + p.Error)
	case p.Depends != "":
		return "Blocked by " + p.Depends
	case p.Reason != "":
		return p.Reason
	default:
		return p.Status
	}
}

func Number(v string) int { n, _ := strconv.Atoi(v); return max(0, n) }

func (s Summary) Count(k string) int { return Number(s.Stats[k]) }
func (s Summary) Done() int {
	return s.Count("built") + s.Count("failed") + s.Count("skipped") + s.Count("ignored") + s.Count("inspected") + s.Count("fetched")
}

func (s Summary) Total() int     { return max(s.Done(), s.Count("queued")) }
func (s Summary) Remaining() int { return s.Total() - s.Done() }
func (s Summary) Percent() int   { return s.Done() * 100 / max(1, s.Total()) }

// Completed includes finished builds with failed packages, but excludes
// interrupted builds and crashes even when their jobs have stopped.
func (s Summary) Completed() bool {
	return strings.TrimSuffix(strings.TrimPrefix(s.Status, "stopped:"), ":") == "done"
}

func (s Summary) Active() bool {
	if strings.HasPrefix(s.Status, "stopped:") {
		return false
	}
	switch strings.TrimSuffix(s.Status, ":") {
	case "done", "sigterm", "sigint", "crashed", "stop", "stopped":
		return false
	case "":
		return false
	}
	// A resumed build can retain the previous run's .poudriere.ended.
	return true
}

func (s Summary) State() string {
	if s.Active() {
		return "Running"
	}
	if s.Count("failed") > 0 || strings.Contains(s.Status, "crashed") {
		return "Failed"
	}
	if strings.Contains(s.Status, "done") {
		return "Completed"
	}
	if s.Status == "" && s.Ended == "" {
		return "Pending"
	}
	return "Stopped"
}

func (s Summary) Seconds() int {
	end := Number(s.Ended)
	if s.Active() {
		end = int(time.Now().Unix())
	}
	if Number(s.Started) == 0 {
		return 0
	}
	return max(0, end-Number(s.Started))
}

func Duration(seconds int) string {
	return fmt.Sprintf("%02d:%02d:%02d", seconds/3600, seconds/60%60, seconds%60)
}

type Row struct {
	Port
	Result string `json:"result"`
	Impact int    `json:"impact"`
}

// Rows returns one current result per package. Queued and tobuild are
// inventories, not additional completed packages.
func (b *Build) Rows() []Row {
	n := max(len(b.Ports["queued"]), len(b.Ports["built"]))
	rows := make([]Row, 0, n)
	seen := make(map[string]bool, n)
	for _, k := range []string{"failed", "built", "ignored", "skipped", "fetched", "inspected", "remaining", "queued", "tobuild"} {
		for _, p := range b.Ports[k] {
			if seen[p.Package] {
				continue
			}
			// Without a classifier, the legacy parser puts the final
			// duration into the empty error column. Normalize the view
			// without changing the original report's field layout.
			if k == "failed" && p.Elapsed == "" {
				if _, err := strconv.ParseUint(p.Error, 10, 64); err == nil {
					p.Elapsed, p.Error = p.Error, ""
				}
			}
			seen[p.Package] = true
			status := k
			if status == "tobuild" || status == "remaining" {
				status = "queued"
			}
			rows = append(rows, Row{p, status, b.Skipped[p.Package]})
		}
	}
	return rows
}

// Chain follows the recorded reason for each skip, including indirect
// failures. A truncated or cyclic log must not hang the report.
func (b *Build) Chains() map[string]string {
	edges := make(map[string]string)
	for _, p := range b.Ports["skipped"] {
		edges[p.Package] = p.Depends
	}
	return edges
}

func Chain(edges map[string]string, pkg string) []string {
	path := []string{pkg}
	for next := edges[pkg]; next != "" && !slices.Contains(path, next) && len(path) < 64; next = edges[next] {
		path = append(path, next)
	}
	return path
}
