package web

import (
	"bytes"
	"embed"
	"encoding/json"
	"html/template"
	"io"
	"io/fs"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"poudriere/internal/build"
)

//go:embed templates static
var assets embed.FS

type Server struct {
	mu       sync.Mutex
	watchers map[streamKey]*watcher
	store    *build.Store
	mux      *http.ServeMux
	tmpl     *template.Template
	interval time.Duration
}

func New(store *build.Store) (*Server, error) {
	funcs := template.FuncMap{
		"date": timestamp, "duration": build.Duration, "number": build.Number, "human": human,
		"lower": strings.ToLower, "segments": segments, "jobTime": jobTime, "chain": build.Chain,
		"buildURL": buildURL, "logURL": logURL,
		"states": func() []string { return []string{"Running", "Completed", "Failed", "Stopped", "Pending"} },
		"results": func() []string {
			return []string{"failed", "built", "ignored", "skipped", "queued", "fetched", "inspected"}
		},
	}
	tmpl, err := template.New("console").Funcs(funcs).ParseFS(assets, "templates/*/*.html", "static/icons/*.svg")
	if err != nil {
		return nil, err
	}
	s := &Server{store: store, mux: http.NewServeMux(), tmpl: tmpl, interval: 2 * time.Second}
	for _, pattern := range []string{"/{$}", "/index.html", "/history", "/trends", "/api/v1/trends", "/api/v1/runs", "/api/v1/plan", "/jail.html", "/build.html", "/log", "/api/v1/builds", "/api/v1/build", "/api/v1/ports"} {
		s.mux.HandleFunc("GET "+pattern, s.show)
	}
	for _, pattern := range []string{"/data/.data.json", "/data/{master}/.data.json", "/data/{master}/{name}/.data.json", "/data/{master}/{name}/.data.mini.json"} {
		s.mux.HandleFunc("GET "+pattern, s.legacy)
	}
	s.mux.HandleFunc("GET /data/{master}/{name}/logs/{file}", s.raw)
	s.mux.HandleFunc("GET /data/{master}/{name}/logs", s.inline)
	s.mux.HandleFunc("GET /data/{master}/{name}/logs/{$}", s.inline)
	s.mux.HandleFunc("GET /data/", s.packageLog)
	s.mux.HandleFunc("GET /data/{master}/{name}/logs/{category}/{file}", s.raw)
	s.mux.HandleFunc("GET /data/{master}/{name}/{$}", s.inline)
	s.mux.HandleFunc("GET /data/{master}/{name}/index.html", s.inline)
	s.mux.HandleFunc("GET /data/{master}/{name}/build.html", s.inline)
	s.mux.HandleFunc("GET /api/v1/events", s.events)
	s.mux.HandleFunc("GET /static/", func(w http.ResponseWriter, r *http.Request) {
		f, err := assets.Open(strings.TrimPrefix(r.URL.Path, "/"))
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		st, err := f.Stat()
		if err != nil || !st.Mode().IsRegular() {
			http.NotFound(w, r)
			return
		}
		http.ServeContent(w, r, st.Name(), time.Time{}, f.(io.ReadSeeker))
	})
	return s, nil
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; object-src 'none'; frame-ancestors 'none'; base-uri 'none'; form-action 'self'")
	w.Header().Set("Referrer-Policy", "no-referrer")
	w.Header().Set("Cache-Control", "no-cache")
	s.mux.ServeHTTP(w, r)
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}

func writePorts(w http.ResponseWriter, pagination pager, rows []build.Row) {
	writeJSON(w, struct {
		pager
		Ports []build.Row `json:"ports"`
	}{pagination, rows})
}

func (s *Server) inline(w http.ResponseWriter, r *http.Request) {
	http.Redirect(w, r, buildURL(r.PathValue("master"), r.PathValue("name")), http.StatusFound)
}

func (s *Server) packageLog(w http.ResponseWriter, r *http.Request) {
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/data/"), "/")
	var master, port, version string
	switch {
	case len(parts) == 4 && parts[0] == "latest-per-pkg":
		port, version = parts[1], parts[2]
	case len(parts) == 3 && parts[1] == "latest-per-pkg" && build.Valid(parts[0]):
		master = parts[0]
	default:
		http.NotFound(w, r)
		return
	}
	file := parts[len(parts)-1]
	f, err := s.store.LatestLog(master, port, version, file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	http.ServeContent(w, r, file, time.Time{}, f)
}

func (s *Server) raw(w http.ResponseWriter, r *http.Request) {
	switch r.PathValue("category") {
	case "", "errors", "built", "ignored", "fetched":
	default:
		http.NotFound(w, r)
		return
	}
	file := r.PathValue("file")
	f, err := s.store.Log(r.PathValue("master"), r.PathValue("name"), file)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	defer f.Close()
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	phase, attempt := r.URL.Query().Get("phase"), r.URL.Query().Get("attempt")
	if phase != "" || attempt != "" {
		if info, e := f.Stat(); e == nil {
			phases := s.store.LogPhases(r.PathValue("master"), r.PathValue("name"), file, info.Size())
			if start, end, ok := build.LogRange(phases, phase, attempt); ok {
				http.ServeContent(w, r, file, time.Time{}, io.NewSectionReader(f, start, end-start))
				return
			}
		}
		http.NotFound(w, r)
		return
	}
	http.ServeContent(w, r, file, time.Time{}, f)
}

func (s *Server) show(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p := page{Kind: "overview", Title: "Build overview", Query: q, Master: q.Get("mastername"), Name: q.Get("build"), File: q.Get("file")}
	if p.Name == "" {
		p.Name = "latest"
	}
	switch r.URL.Path {
	case "/api/v1/plan":
		p.window(0)
		ports, total, ok := s.store.PlanPage(p.Master, p.Name, q.Get("action"), q.Get("q"), build.Number(q.Get("page")), p.Pager.Size)
		if !ok {
			http.NotFound(w, r)
			return
		}
		p.window(total)
		writeJSON(w, struct {
			pager
			Ports []build.PlannedPort `json:"ports"`
		}{p.Pager, ports})
		return
	case "/api/v1/runs":
		runs, ok := s.store.Execution(p.Master, p.Name)
		if !ok {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, runs)
		return
	case "/trends", "/api/v1/trends":
		p.Kind, p.Title = "trends", "Port trends"
		p.window(0)
		trends, total, err := s.store.TrendPage(p.Master, q.Get("q"), q.Get("status"), q.Get("arch"), build.Number(q.Get("page")), p.Pager.Size)
		if err != nil {
			http.Error(w, "Cannot read port history", 500)
			return
		}
		p.window(total)
		p.Trends = trends
		if r.URL.Path == "/api/v1/trends" {
			writeJSON(w, struct {
				pager
				Trends []build.Trend `json:"trends"`
			}{p.Pager, p.Trends})
			return
		}
	case "/log":
		f, err := s.store.Log(p.Master, p.Name, p.File)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		defer f.Close()
		p.Log, _, err = tail(f)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if st, e := f.Stat(); e == nil {
			p.Phases = s.store.LogPhases(p.Master, p.Name, p.File, st.Size())
		}
		p.Title = p.File
		p.Kind = "log"
	case "/build.html", "/api/v1/build", "/api/v1/ports":
		p.window(0)
		var indexed build.Page
		ok := false
		if r.URL.Path != "/api/v1/build" {
			indexed, ok = s.store.PortPage(p.Master, p.Name, q.Get("status"), q.Get("q"), q.Get("sort"), build.Number(q.Get("page")), p.Pager.Size, r.URL.Path == "/build.html")
		}
		if ok && r.URL.Path == "/api/v1/ports" {
			p.window(indexed.Total)
			writePorts(w, p.Pager, indexed.Rows)
			return
		}
		read := s.store.Read
		if ok || r.URL.Path == "/api/v1/build" {
			read = s.store.Activity
		}
		resolved := p.Name
		if ok {
			resolved = indexed.Name
		}
		b, err := read(p.Master, resolved)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		if r.URL.Path == "/api/v1/build" {
			writeJSON(w, struct {
				build.Summary
				Jobs []build.Job       `json:"jobs"`
				Snap map[string]string `json:"snap"`
			}{b.Summary, b.Jobs, b.Snap})
			return
		}
		p.Kind = "build"
		if ok {
			p.Build = b
			p.Master = b.Master
			p.Name = b.Name
			p.Title = b.Name
			p.Execution, _ = s.store.Execution(p.Master, p.Name)
			p.Details = indexed.Details
			p.Ports, p.Blockers, p.Chains = indexed.Rows, indexed.Blockers, indexed.Chains
			p.window(indexed.Total)
		} else {
			p.results(b)
		}
		if r.URL.Path == "/api/v1/ports" {
			writePorts(w, p.Pager, p.Ports)
			return
		}
	default:
		var list []build.Summary
		var err error
		var master string
		switch {
		case r.URL.Path == "/jail.html" || (r.URL.Path == "/api/v1/builds" && p.Master != ""):
			p.Kind, p.Title, master = "jail", p.Master, p.Master
		case r.URL.Path == "/history" || q.Get("all") == "1":
			p.Kind, p.Title = "history", "Build history"
		}
		p.window(0)
		var h build.HistoryWindow
		var indexed bool
		if p.Kind == "history" || master != "" {
			h, indexed = s.store.HistoryPage(master, q.Get("status"), q.Get("q"), q.Get("sort"), build.Number(q.Get("page")), p.Pager.Size)
		}
		if indexed {
			p.Stats = totals{h.Running, h.Completed, h.Failed, h.Ports}
			p.Builds = h.Builds
			p.window(h.Total)
		} else {
			if p.Kind == "jail" {
				list, err = s.store.History(master)
			} else {
				list, err = s.store.List(p.Kind == "history")
			}
			if err != nil {
				http.NotFound(w, r)
				return
			}
			p.history(list)
		}
		if r.URL.Path == "/api/v1/builds" {
			writeJSON(w, struct {
				pager
				Builds []build.Summary `json:"builds"`
			}{p.Pager, p.Builds})
			return
		}
	}
	if r.Header.Get("X-Poudriere-Rows") != "" && (p.Kind == "build" || p.Kind == "overview" || p.Kind == "jail" || p.Kind == "history") {
		w.Header().Set("Cache-Control", "no-store")
		if p.Kind != "build" || r.Header.Get("X-Poudriere-Build") == url.QueryEscape(p.Name) {
			if err := s.delta(w, r, p); err != nil {
				http.Error(w, "Cannot render update", 500)
			}
			return
		}
	}
	var out bytes.Buffer
	if err := s.tmpl.ExecuteTemplate(&out, "layout", p); err != nil {
		http.Error(w, "Could not render report", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	out.WriteTo(w)
}

// Export produces a standalone report. Only embedded, developer-authored CSS
// is trusted. All build data goes through html/template's normal escaping.
func (s *Server) Export(w io.Writer, master, name string) error {
	return s.export(w, master, name, "")
}

// BuildReport emits a colocated report without requiring a running server.
func BuildReport(w io.Writer, root, master, name string, hosted bool, base string) error {
	store, err := build.Open(root)
	if err != nil {
		return err
	}
	defer store.Close()
	app, err := New(store)
	if err != nil {
		return err
	}
	logs := "logs/"
	if hosted {
		logs = base + "/data/" + url.PathEscape(master) + "/" + url.PathEscape(name) + "/logs/"
	}
	return app.export(w, master, name, logs)
}

func (s *Server) export(w io.Writer, master, name, logs string) error {
	b, err := s.store.Read(master, name)
	if err != nil {
		return err
	}
	p := page{Static: true, Kind: "build", Query: url.Values{}, LogRoot: logs}
	p.results(b)
	var css strings.Builder
	for _, file := range []string{"theme", "layout", "components", "dashboard"} {
		data, err := fs.ReadFile(assets, "static/css/"+file+".css")
		if err != nil {
			return err
		}
		css.Write(data)
	}
	return s.tmpl.ExecuteTemplate(w, "layout", struct {
		page
		CSS template.CSS
	}{p, template.CSS(css.String())})
}

// The legacy index keys are master names and build names. "latest" is
// a string in jail indexes, but a nested object in the top-level index.
func (s *Server) legacy(w http.ResponseWriter, r *http.Request) {
	master, name := r.PathValue("master"), r.PathValue("name")
	switch {
	case master == "":
		list, err := s.store.List(false)
		if err != nil {
			http.Error(w, "Cannot list builds", 500)
			return
		}
		index := map[string]any{}
		for _, b := range list {
			index[b.Master] = map[string]any{
				"latest": b, "mastername": b.Master, "jailname": b.Jail, "ptname": b.Tree, "setname": b.Set, "started": b.Started, "ended": b.Ended, "status": b.Status,
			}
		}
		writeJSON(w, map[string]any{"masternames": index})
	case name == "":
		list, err := s.store.History(master)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		index := map[string]any{}
		for _, b := range list {
			index[b.Name] = b
		}
		if b, err := s.store.Summary(master, "latest"); err == nil && index[b.Name] != nil {
			index["latest"] = b.Name
		}
		writeJSON(w, map[string]any{"builds": index})
	case strings.HasSuffix(r.URL.Path, ".mini.json"):
		b, err := s.store.Summary(master, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, b)
	default:
		b, err := s.store.Read(master, name)
		if err != nil {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, b.Legacy())
	}
}

func (s *Server) Listen(addr string) *http.Server {
	return &http.Server{Addr: addr, Handler: s, ReadHeaderTimeout: 5 * time.Second, IdleTimeout: time.Minute, MaxHeaderBytes: 64 << 10}
}
