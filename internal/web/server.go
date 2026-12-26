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
	"time"

	"poudriere/internal/build"
)

//go:embed templates static
var assets embed.FS

type Server struct {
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
	for _, pattern := range []string{"/{$}", "/index.html", "/history", "/jail.html", "/build.html", "/log", "/api/v1/builds", "/api/v1/build", "/api/v1/ports"} {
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
	http.ServeContent(w, r, file, time.Time{}, f)
}

func (s *Server) show(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	p := page{Kind: "overview", Title: "Build overview", Query: q, Master: q.Get("mastername"), Name: q.Get("build"), File: q.Get("file")}
	if p.Name == "" {
		p.Name = "latest"
	}
	switch r.URL.Path {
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
		p.Title = p.File
		p.Kind = "log"
	case "/build.html", "/api/v1/build", "/api/v1/ports":
		read := s.store.Read
		if r.URL.Path == "/api/v1/build" {
			read = s.store.Activity
		}
		b, err := read(p.Master, p.Name)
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
		p.results(b)
		if r.URL.Path == "/api/v1/ports" {
			writeJSON(w, struct {
				pager
				Ports []build.Row `json:"ports"`
			}{p.Pager, p.Ports})
			return
		}
	default:
		var list []build.Summary
		var err error
		switch {
		case r.URL.Path == "/jail.html" || (r.URL.Path == "/api/v1/builds" && p.Master != ""):
			p.Kind = "jail"
			p.Title = p.Master
			list, err = s.store.History(p.Master)
		case r.URL.Path == "/history" || q.Get("all") == "1":
			p.Kind = "history"
			p.Title = "Build history"
			list, err = s.store.List(true)
		default:
			list, err = s.store.List(false)
		}
		if err != nil {
			http.NotFound(w, r)
			return
		}
		p.history(list)
		if r.URL.Path == "/api/v1/builds" {
			writeJSON(w, struct {
				pager
				Builds []build.Summary `json:"builds"`
			}{p.Pager, p.Builds})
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
