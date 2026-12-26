package web

import (
	"cmp"
	"fmt"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"poudriere/internal/build"
)

type page struct {
	LogRoot                         string
	Kind, Title, Master, Name, File string
	Query                           url.Values
	Stats                           totals
	Builds                          []build.Summary
	Build                           *build.Build
	Ports                           []build.Row
	Chains                          map[string]string
	Blockers                        []build.Row
	Log                             string
	Static                          bool
	Pager                           pager
}

type totals struct {
	Running, Completed, Failed, Ports int
}

type pager struct {
	Page        int    `json:"page"`
	Size        int    `json:"size"`
	Total       int    `json:"total"`
	First, Last int    `json:"-"`
	Prev, Next  string `json:"-"`
}

func (p page) Link(key, value string) string {
	q := url.Values{}
	for k, v := range p.Query {
		q[k] = v
	}
	q.Del("page")
	if value != "" {
		q.Set(key, value)
	} else {
		q.Del(key)
	}
	return "?" + q.Encode()
}

func (p page) Sort(key string) string {
	if p.Query.Get("sort") == key {
		key = "-" + key
	}
	return p.Link("sort", key)
}

func (p *page) window(n int) (int, int) {
	size := build.Number(p.Query.Get("size"))
	if size == 0 {
		size = 25
	}
	size = min(size, 200)
	num := min(max(1, build.Number(p.Query.Get("page"))), max(1, (n+size-1)/size))
	start := (num - 1) * size
	end := min(n, start+size)
	p.Pager = pager{Page: num, Size: size, Total: n, First: min(start+1, n), Last: end}
	if start > 0 {
		p.Pager.Prev = p.Link("page", strconv.Itoa(num-1))
	}
	if end < n {
		p.Pager.Next = p.Link("page", strconv.Itoa(num+1))
	}
	return start, end
}

func match(q url.Values, state string, values ...string) bool {
	if filter := q.Get("status"); filter != "" && !strings.EqualFold(filter, state) {
		return false
	}
	search := strings.ToLower(strings.TrimSpace(q.Get("q")))
	if search == "" {
		return true
	}
	for _, s := range values {
		if strings.Contains(strings.ToLower(s), search) {
			return true
		}
	}
	return false
}

func (p *page) history(list []build.Summary) {
	p.Builds = []build.Summary{}
	for _, b := range list {
		switch b.State() {
		case "Running":
			p.Stats.Running++
		case "Completed":
			p.Stats.Completed++
		case "Failed":
			p.Stats.Failed++
		}
		p.Stats.Ports += b.Count("built")
		if match(p.Query, b.State(), b.Master, b.Name, b.Jail, b.Tree, b.Set, b.GitHash) {
			p.Builds = append(p.Builds, b)
		}
	}
	key := p.Query.Get("sort")
	slices.SortStableFunc(p.Builds, func(a, b build.Summary) int {
		if strings.HasPrefix(key, "-") {
			a, b = b, a
		}
		switch strings.TrimPrefix(key, "-") {
		case "master":
			return cmp.Compare(a.Master, b.Master)
		case "name":
			return cmp.Compare(a.Name, b.Name)
		case "status":
			return cmp.Compare(a.State(), b.State())
		case "failed":
			return cmp.Compare(a.Count("failed"), b.Count("failed"))
		case "started":
			return cmp.Compare(build.Number(a.Started), build.Number(b.Started))
		}
		return 0
	})
	lo, hi := p.window(len(p.Builds))
	p.Builds = p.Builds[lo:hi]
}

func (p *page) results(b *build.Build) {
	p.Build = b
	p.Master = b.Master
	p.Name = b.Name
	p.Title = b.Name
	p.Chains = b.Chains()
	p.Ports = []build.Row{}
	for _, row := range b.Rows() {
		if row.Impact > 0 {
			p.Blockers = append(p.Blockers, row)
		}
		if p.Static || match(p.Query, row.Result, row.Package, row.Origin, row.Flavor, row.Detail()) {
			p.Ports = append(p.Ports, row)
		}
	}
	slices.SortStableFunc(p.Blockers, func(a, b build.Row) int { return cmp.Compare(b.Impact, a.Impact) })
	p.Blockers = p.Blockers[:min(len(p.Blockers), 5)]
	if p.Static {
		return
	}
	key := p.Query.Get("sort")
	if key != "" {
		slices.SortStableFunc(p.Ports, func(a, b build.Row) int {
			if strings.HasPrefix(key, "-") {
				a, b = b, a
			}
			switch strings.TrimPrefix(key, "-") {
			case "package":
				return cmp.Compare(a.Package, b.Package)
			case "origin":
				return cmp.Compare(a.Origin, b.Origin)
			case "elapsed":
				return cmp.Compare(build.Number(a.Elapsed), build.Number(b.Elapsed))
			case "status":
				return cmp.Compare(a.Result, b.Result)
			case "impact":
				return cmp.Compare(a.Impact, b.Impact)
			}
			return 0
		})
	}
	lo, hi := p.window(len(p.Ports))
	p.Ports = p.Ports[lo:hi]
}

func timestamp(v string) string {
	if build.Number(v) == 0 {
		return "—"
	}
	return time.Unix(int64(build.Number(v)), 0).UTC().Format("02 Jan 2006 · 15:04 UTC")
}

func jobTime(b *build.Build, j build.Job) string {
	if j.Started == "" {
		return "—"
	}
	// Newer jobs and snap_now use a monotonic clock. Avoid subtracting
	// monotonic seconds from a wall clock timestamp.
	now := build.Number(b.Snap["now"])
	if build.Number(j.Started) > 1000000000 && b.Active() {
		now = int(time.Now().Unix())
	}
	if now == 0 {
		now = build.Number(j.Elapsed)
	}
	return build.Duration(max(0, now-build.Number(j.Started)))
}

func human(n int) string {
	str := strconv.Itoa(n)
	for i := len(str) - 3; i > 0; i -= 3 {
		str = str[:i] + "," + str[i:]
	}
	return str
}

type segment struct {
	Key, Label   string
	N            int
	Start, Width float64
}

func segments(b build.Summary) []segment {
	var result []segment
	var x float64
	for _, k := range []string{"built", "fetched", "failed", "ignored", "inspected", "skipped", "remaining"} {
		count := b.Count(k)
		if k == "remaining" {
			count = b.Remaining()
		}
		if count == 0 && (k == "inspected" || k == "fetched") {
			continue
		}
		width := 100 * float64(count) / float64(max(1, b.Total()))
		result = append(result, segment{k, strings.ToUpper(k[:1]) + k[1:], count, x, width})
		x += width
	}
	return result
}

func buildURL(m, b string) string {
	return fmt.Sprintf("/build.html?mastername=%s&build=%s", url.QueryEscape(m), url.QueryEscape(b))
}

func logURL(m, b, pkg string) string {
	return "/log?" + url.Values{"mastername": {m}, "build": {b}, "file": {pkg + ".log"}}.Encode()
}
