package ucl

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

func TestRemoteConfigInclude(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		switch r.URL.Path {
		case "/rules":
			fmt.Fprint(w, `command bulk {user "root"}`)
		case "/broken":
			fmt.Fprint(w, "command {")
		case "/nested":
			fmt.Fprint(w, `.include "/etc/passwd"`)
		case "/large":
			fmt.Fprint(w, strings.Repeat("x", documentLimit+1))
		default:
			http.NotFound(w, r)
		}
	}))
	defer server.Close()
	file := filepath.Join(t.TempDir(), "poudriered.conf")
	read := func(input string) (string, error) {
		if err := os.WriteFile(file, []byte(input), 0600); err != nil {
			t.Fatal(err)
		}
		out, err := DaemonConfig(file)
		return string(out), err
	}
	for _, prefix := range []string{".include", ".include(url=false)", ".include(url=true,sign=true)", ".load(key=a)"} {
		if _, err := read(prefix + ` "` + server.URL + `/rules"`); err == nil {
			t.Fatal(prefix)
		}
	}
	request := `.include(url=true) "` + server.URL + `/rules"`
	if _, err := QueueData([]byte(request)); err == nil {
		t.Fatal("queue macro")
	}
	if _, err := PackageManifest(t.Context(), []byte(request)); err == nil {
		t.Fatal("manifest macro")
	}
	if hits.Load() != 0 {
		t.Fatal(hits.Load())
	}
	for _, endpoint := range []string{"missing", "nested", "broken", "large"} {
		if out, err := read(`.include(url=true) "` + server.URL + "/" + endpoint + `"`); err == nil {
			t.Fatal(endpoint, out)
		}
	}
	for _, prefix := range []string{".try_include(url=true)", ".include(url=true,try=true)"} {
		out, err := read(prefix + ` "` + server.URL + `/missing"
` + request + "\nforeground=true\n")
		if err != nil || !strings.Contains(out, `"command":{"bulk":{"user":"root"}}`) || !strings.Contains(out, `"foreground":true`) {
			t.Fatal(out, err)
		}
	}
}

func TestRemoteIncludeScope(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, "user=remote\n")
	}))
	defer server.Close()
	file := filepath.Join(t.TempDir(), "poudriered.conf")
	for _, tc := range []struct{ source, want string }{
		{".include(url=true) %q\nnext=1", "{\"user\":\"remote\",\"next\":1}"},
		{"command { .include(url=true) %q\nlocal=1 }\nnext=2", "{\"command\":{\"user\":\"remote\",\"local\":1},\"next\":2}"},
		{"user=local\n.include(url=true,duplicate=rewrite) %q\nnext=2", "{\"user\":\"remote\",\"next\":2}"},
		{"user=local\n.include(url=true,duplicate=error) %q\nnext=2", ""},
		{"user=local\n.include(url=true,priority=5) %q\nuser=last", "{\"user\":\"remote\"}"},
		{"user=local\n.include(url=true) %q\nuser=last", "{\"user\":\"local\",\"user\":\"remote\",\"user\":\"last\"}"},
	} {
		if err := os.WriteFile(file, []byte(fmt.Sprintf(tc.source, server.URL)), 0600); err != nil {
			t.Fatal(err)
		}
		got, err := DaemonConfig(file)
		if (err != nil) != (tc.want == "") || string(got) != tc.want {
			t.Errorf("%s: got %s (%v)", tc.source, got, err)
		}
	}
}
