package web

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"strings"

	"poudriere/internal/build"
)

type portRow struct {
	Page *page
	Row  build.Row
}

func (p page) PortRow(r build.Row) portRow { return portRow{&p, r} }

// Recompute order on each snapshot. A change outside the visible window
// can move rows across a page boundary or change a blocker on this page.
type delta struct {
	Summary string            `json:"summary"`
	Pager   string            `json:"pager"`
	Count   string            `json:"count"`
	Order   []string          `json:"order"`
	Changed map[string]string `json:"changed"`
}

func (s *Server) delta(w http.ResponseWriter, r *http.Request, p page) error {
	known := map[string]bool{}
	for _, key := range strings.Fields(r.Header.Get("X-Poudriere-Rows")) {
		known[key] = true
	}
	d := delta{Order: []string{}, Changed: map[string]string{}, Count: human(p.Pager.Total)}
	var buf bytes.Buffer
	render := func(name string, v any) (string, error) {
		buf.Reset()
		if err := s.tmpl.ExecuteTemplate(&buf, name, v); err != nil {
			return "", err
		}
		hash := sha256.Sum256(buf.Bytes())
		key := hex.EncodeToString(hash[:12])
		if !known[key] {
			d.Changed[key] = buf.String()
		}
		return key, nil
	}
	summary := "historySummary"
	if p.Kind == "build" {
		summary = "buildSummary"
	}
	var err error
	if d.Summary, err = render(summary, p); err != nil {
		return err
	}
	if d.Pager, err = render("pager", p.Pager); err != nil {
		return err
	}
	for _, v := range p.Ports {
		key, err := render("portRow", p.PortRow(v))
		if err != nil {
			return err
		}
		d.Order = append(d.Order, key)
	}
	for _, v := range p.Builds {
		key, err := render("buildRow", v)
		if err != nil {
			return err
		}
		d.Order = append(d.Order, key)
	}
	writeJSON(w, d)
	return nil
}
