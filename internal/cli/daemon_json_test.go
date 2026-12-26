package cli

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"poudriere/internal/ucl"
)

func TestRemoteDaemonPolicy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		fmt.Fprint(w, "operation status { user 42 }")
	}))
	defer server.Close()
	dir := t.TempDir()
	fixture(t, dir, "policy", fmt.Sprintf(".include(url=true) %q\n", server.URL))
	cfg, err := readDaemon(filepath.Join(dir, "policy"))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.permits(42, nil, "operation", "status", "") || cfg.permits(43, nil, "operation", "status", "") {
		t.Fatal("remote grant was lost or broadened")
	}
}

func TestNativeDaemonPolicy(t *testing.T) {
	dir := t.TempDir()
	const config = `.try_include "missing"
.include(prefix=true,key=operation) "$CURDIR/permissions"
operation status { user 9 }
`
	fixture(t, dir, "policy", config)
	fixture(t, dir, "permissions", `status { user 3; user [4, 5] }`)
	cfg, err := readDaemon(filepath.Join(dir, "policy"))
	if err != nil {
		t.Fatal(err)
	}
	for _, id := range []uint32{3, 4, 5, 9} {
		if !cfg.permits(id, nil, "operation", "status", "") {
			t.Errorf("missing grant for %d", id)
		}
	}
	if cfg.permits(6, nil, "operation", "status", "") {
		t.Fatal("unexpected grant")
	}

	for _, bad := range []string{
		`.include "missing"`, `.include "policy"`,
		`{operation "*" {user "*"}`, `{} operation "*" {user "*"}`,
		`socket=`, `operation "*" {user "*"} .include`,
	} {
		fixture(t, dir, "policy", bad)
		if _, e := readDaemon(filepath.Join(dir, "policy")); e == nil {
			t.Errorf("accepted malformed policy %q", bad)
		}
	}
}

func TestDataCannotLoadConfiguration(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "access", "command=bulk;")
	for _, directive := range []string{".include", ".try_include", ".load", ".inherit", ".priority"} {
		body := directive + " \"" + dir + "/access\";"
		if _, err := ucl.QueueData([]byte(body)); err == nil {
			t.Errorf("accepted %q", body)
		}
		if _, err := readPending("[{command=bulk;" + body + "}]"); err == nil {
			t.Errorf("accepted %q on restart", body)
		}
	}
	req := parseRequest(`command=bulk;arguments="$CURDIR $FILENAME";keep=yes`)
	if req.failure != "" || req.args != "$CURDIR $FILENAME" || !req.keep {
		t.Fatal(req)
	}
	if r := parseRequest(`command=bulk;arguments=null;keep=yes;`); r.failure != "Expecting a string for the arguments" || !r.keep {
		t.Fatal(r)
	}
}

func TestDaemonRequestsWithoutHelpers(t *testing.T) {
	t.Setenv("PATH", t.TempDir())
	for _, line := range []string{"operation=status;", `{"operation":"status"}`} {
		if r := parseRequest(line); r.failure != "" || r.name != "status" {
			t.Error(r)
		}
	}
	for _, line := range []string{"operation=status;operation=quit;", `{"operation":"status","operation":"quit"}`} {
		if parseRequest(line).failure == "" {
			t.Errorf("discarded duplicate operation in %q", line)
		}
	}
}
