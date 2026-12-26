package web

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"poudriere/internal/build"
)

func write(t *testing.T, path, v string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(v), 0644); err != nil {
		t.Fatal(err)
	}
}

func fixture(t *testing.T) (*Server, string) {
	t.Helper()
	root := t.TempDir()
	dir := root + "/m/b"
	if err := os.MkdirAll(dir+"/logs", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("b", root+"/m/latest"); err != nil {
		t.Fatal(err)
	}
	for k, v := range map[string]string{
		"status": "parallel_build:", "jailname": "14amd64",
		"ports.built":   "x/a a-1 10\nx/b b-1 20\n",
		"ports.failed":  "x/z z-1 build compiler_error 60\n",
		"ports.ignored": "x/y y-1 untrusted <script> bin\\lib [a,b,]\n",
		"ports.skipped": "x/c c-1 z-1\n",
	} {
		write(t, dir+"/.poudriere."+k, v)
	}
	write(t, dir+"/logs/z-1.log", "<script>bad</script>\n")
	store, err := build.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { store.Close() })
	app, err := New(store)
	if err != nil {
		t.Fatal(err)
	}
	app.interval = 10 * time.Millisecond
	return app, dir
}

func get(s *Server, path string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	s.ServeHTTP(rec, httptest.NewRequest("GET", path, nil))
	return rec
}

func TestViews(t *testing.T) {
	s, _ := fixture(t)
	for path, content := range map[string]string{
		"/": "14amd64", "/history": "Build history", "/jail.html?mastername=m": "b",
		"/build.html?mastername=m&build=latest":  "&lt;script&gt;",
		"/log?mastername=m&build=b&file=z-1.log": "&lt;script&gt;bad",
		"/api/v1/builds":                         "14amd64", "/api/v1/build?mastername=m": "parallel_build:",
		"/data/.data.json": `"masternames"`, "/data/m/.data.json": `"latest":"b"`,
		"/data/m/b/.data.mini.json": `"buildname":"b"`, "/data/m/latest/.data.json": `bin\\lib [a,b,]`,
		"/data/m/latest/logs/errors/z-1.log": "<script>", "/static/js/events.js": "EventSource",
	} {
		r := get(s, path)
		if r.Code != 200 || !strings.Contains(r.Body.String(), content) {
			t.Fatalf("%s: %d %s", path, r.Code, r.Body.String())
		}
		if strings.Contains(r.Header().Get("Content-Type"), "json") && !json.Valid(r.Body.Bytes()) {
			t.Fatal(path)
		}
	}
	r := get(s, "/api/v1/ports?mastername=m&status=built&q=x%2F&sort=-elapsed&size=1&page=2")
	if !strings.Contains(r.Body.String(), `"total":2`) || !strings.Contains(r.Body.String(), `"a-1"`) || strings.Contains(r.Body.String(), `"b-1"`) {
		t.Fatal(r.Body.String())
	}
	var buf bytes.Buffer
	if err := s.Export(&buf, "m", "latest"); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []string{"<script", "/static/", "/log?", "ZgotmplZ"} {
		if strings.Contains(buf.String(), bad) {
			t.Fatal(bad)
		}
	}
	if !strings.Contains(buf.String(), "compiler_error") {
		t.Fatal("incomplete report")
	}
}

func TestConfined(t *testing.T) {
	s, d := fixture(t)
	write(t, d+"/secret", "never expose")
	for src, dst := range map[string]string{"../secret": d + "/logs/secret.log", "/etc/passwd": d + "/logs/out.log", "../../": d + "/../evil"} {
		if err := os.Symlink(src, dst); err != nil {
			t.Fatal(err)
		}
	}
	for _, path := range []string{
		"/data/m/b/secret", "/data/m/b/.poudriere.status", "/data/m/b/logs/secret.log",
		"/data/m/b/logs/out.log", "/data/m/b/logs/%2e%2e%2fsecret.log",
		"/api/v1/events?mastername=m&build=b&file=out.log", "/build.html?mastername=m&build=evil",
		"/log?mastername=m&build=b&file=..%2Fsecret", "/log?mastername=m&build=b&file=secret.log",
		"/jail.html?mastername=..", "/static/", "/static/%2e%2e/templates/layouts/base.html",
	} {
		r := get(s, path)
		if r.Code == 200 || strings.Contains(r.Body.String(), "never expose") {
			t.Fatal(path)
		}
	}
}

func stream(t *testing.T, s *Server, query string) func(string) string {
	t.Helper()
	srv := httptest.NewServer(s)
	t.Cleanup(srv.Close)
	client := srv.Client()
	client.Timeout = 4 * time.Second
	res, err := client.Get(srv.URL + "/api/v1/events?" + query)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { res.Body.Close() })
	if res.Header.Get("Content-Type") != "text/event-stream" {
		t.Fatal(res.Status)
	}
	reader := bufio.NewReader(res.Body)
	return func(kind string) string {
		t.Helper()
		line, err := reader.ReadString('\n')
		if err != nil || line != "event: "+kind+"\n" {
			t.Fatalf("expected %s, got %s (%v)", kind, line, err)
		}
		data, err := reader.ReadString('\n')
		if err != nil {
			t.Fatal(err)
		}
		if _, err = io.ReadFull(reader, make([]byte, 1)); err != nil {
			t.Fatal(err)
		}
		return data
	}
}

func TestEvents(t *testing.T) {
	s, d := fixture(t)
	read := stream(t, s, "mastername=m&build=b")
	first := read("snapshot")
	write(t, d+"/.poudriere.status", "stopped:done:")
	if next := read("snapshot"); next == first {
		t.Fatal("no new revision")
	}
	tail := stream(t, s, "mastername=m&build=b&file=z-1.log")
	tail("reset")
	file := d + "/logs/z-1.log"
	f, err := os.OpenFile(file, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString("new\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()
	if data := tail("append"); data != "data: \"new\\n\"\n" {
		t.Fatal(data)
	}
	write(t, file, "short")
	if data := tail("reset"); data != "data: \"short\"\n" {
		t.Fatal(data)
	}
	if err = os.Remove(file); err != nil {
		t.Fatal(err)
	}
	tail("gone")
	write(t, file, "replacement\n")
	if got := tail("reset"); got != "data: \"replacement\\n\"\n" {
		t.Fatal(got)
	}
}

func TestLogStreamBoundaries(t *testing.T) {
	s, d := fixture(t)
	file := d + "/logs/z-1.log"
	write(t, file, "first: \xe2\x82")
	read := stream(t, s, "mastername=m&build=b&file=z-1.log")
	if got := read("reset"); got != "data: \"first: \"\n" {
		t.Fatal(got)
	}
	f, err := os.OpenFile(file, os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err = f.WriteAt([]byte{0xac}, int64(len("first: ")+2)); err != nil {
		t.Fatal(err)
	}
	if got := read("append"); got != "data: \"€\"\n" {
		t.Fatal(got)
	}
	if _, err = f.WriteAt([]byte("new and longer"), 0); err != nil {
		t.Fatal(err)
	}
	if got := read("reset"); got != "data: \"new and longer\"\n" {
		t.Fatal(got)
	}
}

func TestStreamFollowsLatestAcrossGap(t *testing.T) {
	s, d := fixture(t)
	master := filepath.Dir(d)
	read := stream(t, s, "mastername=m&build=latest")
	first := read("snapshot")
	if err := os.Remove(master + "/latest"); err != nil {
		t.Fatal(err)
	}
	read("gone")
	if err := os.Mkdir(master+"/c", 0755); err != nil {
		t.Fatal(err)
	}
	write(t, master+"/c/.poudriere.status", "starting:")
	if err := os.Symlink("c", master+"/latest"); err != nil {
		t.Fatal(err)
	}
	if got := read("snapshot"); got == first {
		t.Fatal("stream still follows the old build")
	}
}

func TestDependencyDiagram(t *testing.T) {
	app, dir := fixture(t)
	write(t, dir+"/.poudriere.ports.skipped", "x/c c-1 lib-1\nx/lib lib-1 z-1\n")
	r := get(app, "/build.html?mastername=m&build=latest&status=skipped")
	if r.Code != 200 {
		t.Fatal(r.Code)
	}
	_, html, ok := strings.Cut(r.Body.String(), `<details data-package="c-1">`)
	diagram, _, _ := strings.Cut(html, "</details>")
	if !ok || strings.Count(diagram, "<circle ") != 3 || !strings.Contains(diagram, "<code>z-1</code>") {
		t.Fatal(diagram)
	}
}

func TestLargeLiveAndHistoricalReports(t *testing.T) {
	s, dir := fixture(t)
	root := filepath.Dir(filepath.Dir(dir))
	write(t, dir+"/.poudriere.mastername", "m")
	write(t, dir+"/.poudriere.buildname", "b")
	const n = 40000
	var records strings.Builder
	for i := 0; i < n; i++ {
		fmt.Fprintf(&records, "misc/port%05d port%05d-1 %d\n", i, i, i)
	}
	path := dir + "/.poudriere.ports.built"
	write(t, path, records.String())
	publish := func() {
		t.Helper()
		for _, p := range [][2]string{{"build", dir}, {"jail", filepath.Dir(dir)}, {"top", root}} {
			if err := build.Publish(p[0], p[1]); err != nil {
				t.Fatal(err)
			}
		}
	}
	publish()
	// Read the same files through HTTP while subsequent snapshots
	// replace them. An unfinished line must never become a port result.
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := f.WriteString("misc/tail tail-1 "); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		for i := 0; i < 3; i++ {
			if err := build.Publish("build", dir); err != nil {
				result <- err
				return
			}
		}
		result <- nil
	}()
	for i := 0; i < 3; i++ {
		r := get(s, "/api/v1/ports?mastername=m&build=b&status=built&size=25&page=1600")
		var page struct {
			Total int
			Ports []json.RawMessage
		}
		if err := json.Unmarshal(r.Body.Bytes(), &page); r.Code != 200 || err != nil || page.Total != n || len(page.Ports) != 25 {
			t.Fatalf("page %d count %d: %v", r.Code, page.Total, err)
		}
		for _, path := range []string{dir + "/.data.json", dir + "/.data.mini.json", filepath.Dir(dir) + "/.data.json", root + "/.data.json"} {
			data, err := os.ReadFile(path)
			if err != nil || !json.Valid(data) {
				t.Fatalf("%s: %v", path, err)
			}
		}
	}
	if err := <-result; err != nil {
		t.Fatal(err)
	}
	if _, err = f.WriteString("7\n"); err != nil {
		t.Fatal(err)
	}
	write(t, dir+"/.poudriere.status", "stopped:done:")
	publish()
	data, err := os.ReadFile(dir + "/.data.json")
	var report build.Build
	if err != nil || json.Unmarshal(data, &report) != nil || len(report.Ports["built"]) != n+1 {
		t.Fatal(err, len(report.Ports["built"]))
	}
	r := get(s, "/api/v1/ports?mastername=m&build=b&status=built&q=tail")
	if r.Code != 200 || !strings.Contains(r.Body.String(), `"total":1`) || !strings.Contains(r.Body.String(), `"tail-1"`) {
		t.Fatalf("missing final result: %d", r.Code)
	}
}
