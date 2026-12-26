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
