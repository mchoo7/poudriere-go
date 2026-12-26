package cli

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"io"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"poudriere/internal/config"
)

func TestCommandEnvironment(t *testing.T) {
	t.Setenv("VERBOSE", "")
	t.Setenv("SSH_AUTH_SOCK", "/test/ssh")
	t.Setenv("HIDDEN", "secret")
	t.Setenv("CUSTOM", "passed")
	t.Setenv("POUDRIERE_ENV_INHERIT", "CUSTOM")
	t.Setenv("TERM", "vt100")
	dir := t.TempDir()
	c, err := parse([]string{"-vvANe" + dir, "-s", "KEY=one two", "-sKEY=three", "-dX", "--", "jails", "-jliteral", "plain text"})
	if err != nil || c.badEtc != nil || c.command != "jail" {
		t.Fatal(c, err)
	}
	env := c.environment()
	if !slices.Equal(c.args, []string{"-jliteral", "plain text"}) {
		t.Fatal(c.args)
	}
	for _, v := range []string{"FORCE_COLORS=1", "USE_COLORS=no", "KEY=one two", "SETX_EXIT=1", "SSH_AUTH_SOCK=/test/ssh", "CUSTOM=passed", "VERBOSE=2", "USE_DEBUG=yes", "POUDRIERE_ETC=" + dir} {
		if !slices.Contains(env, v) {
			t.Error("missing", v)
		}
	}
	if slices.Contains(env, "HIDDEN=secret") || slices.Contains(env, "KEY=three") {
		t.Fatal(env)
	}
	c.command = "bulk"
	env = c.environment()
	if !slices.Contains(env, "SAVED_TERM=vt100") || slices.Contains(env, "SSH_AUTH_SOCK=/test/ssh") {
		t.Fatal(env)
	}
}

func TestGetopts(t *testing.T) {
	for _, test := range []struct {
		args    string
		message string
	}{{"-Z", "unknown option -Z"}, {"-As", "option -s requires an argument"}, {"-ve", "option -e requires an argument"}} {
		_, err := parse([]string{test.args})
		if !optionError(err) || err.Error() != test.message {
			t.Error(test, err)
		}
	}
	o, err := parse([]string{"-e", filepath.Join(t.TempDir(), "missing"), "-e", t.TempDir(), "version"})
	if err != nil || o.badEtc == nil {
		t.Fatal(o, err)
	}
}

func TestGlobalHelp(t *testing.T) {
	for _, args := range []string{"--help", "-h", "-N --help", "-vh"} {
		if _, err := parse(strings.Fields(args)); !errors.Is(err, flag.ErrHelp) {
			t.Errorf("%s: got %v, want help", args, err)
		}
	}
	c, err := parse([]string{"web", "--help"})
	if err != nil || c.command != "web" || !slices.Equal(c.args, []string{"--help"}) {
		t.Fatalf("subcommand help: %+v, %v", c, err)
	}
	if !strings.Contains(usage, "\n    web ") {
		t.Error("missing web command in top-level usage")
	}
}

func TestBuildOptions(t *testing.T) {
	list := t.TempDir() + "/ports"
	if err := os.WriteFile(list, []byte("# a list\nmisc/a@- # default\nmisc/b@all\n"), 0600); err != nil {
		t.Fatal(err)
	}
	b, err := parseBuild(config.Options{}, "bulk", []string{"-nNNtrjname", "-J2:4", "-f", list, "-psrc", "-zdev"})
	if err != nil || !b.dry || !b.Test || !b.Recursive || b.noRepo != 2 || b.jobs != 2 || b.PrepareJobs != 4 || b.Master() != "name-src-dev" || !slices.Equal(b.Origins, []string{"misc/a@-", "misc/b@all"}) {
		t.Fatal(b, err)
	}
	for _, bad := range []string{"-a misc/foo", "-J2:0 misc/foo", "-J-1 misc/foo", "-f " + list + " misc/bar", "-B../escape misc/foo", "-Z"} {
		if _, err := parseBuild(config.Options{}, "bulk", append([]string{"-jname"}, strings.Fields(bad)...)); err == nil {
			t.Error("accepted", bad)
		}
	}
}

func TestQueueWire(t *testing.T) {
	dir, err := os.MkdirTemp("", "pd-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	path := dir + "/socket"
	listener, err := net.Listen("unix", path)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		conn, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer conn.Close()
		data, err := io.ReadAll(conn)
		if err == nil && string(data) != "command = bulk; arguments = -j jam misc/foo@tiny;\n" {
			err = errors.New(string(data))
		}
		if err == nil {
			_, err = io.WriteString(conn, "queued\n")
		}
		done <- err
	}()
	var output bytes.Buffer
	if err := exchange(t.Context(), path, "command = bulk; arguments = -j jam misc/foo@tiny;", &output); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || output.String() != "queued\n" {
		t.Fatal(output.String(), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := exchange(ctx, path, "operation = status;", io.Discard); err == nil {
		t.Fatal("cancel ignored")
	}
}

func TestTestportOrigin(t *testing.T) {
	for _, args := range []string{"-j j /cat/port/@lite", "-j j -o /cat/port/@lite", "-j j -o other/path -o cat/port@lite"} {
		b, err := parseBuild(config.Options{}, "testport", strings.Fields(args))
		if err != nil || !slices.Equal(b.Origins, []string{"cat/port@lite"}) {
			t.Fatal(args, b.Origins, err)
		}
	}
}

func TestAutomaticQueueWire(t *testing.T) {
	t.Setenv("_POUDRIERE_QUEUED", "")
	dir, err := os.MkdirTemp("", "pd-")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	cfg := config.Settings{QueueSocket: dir + "/socket"}
	if code, _ := forward(t.Context(), cfg, "bulk", []string{"a\noperation=quit"}, false); code != 64 {
		t.Fatal(code)
	}
	listener, err := net.Listen("unix", cfg.QueueSocket)
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	done := make(chan error, 1)
	go func() {
		c, err := listener.Accept()
		if err != nil {
			done <- err
			return
		}
		defer c.Close()
		buf, err := io.ReadAll(c)
		if err == nil {
			q := parseRequest(string(buf))
			if q.kind != "command" || q.name != "bulk" || q.args != "-nj test misc/foo;operation=quit;" || q.failure != "" {
				err = errors.New(string(buf))
			}
		}
		done <- err
	}()
	if code, err := forward(t.Context(), cfg, "bulk", []string{"-nj", "test", "misc/foo;operation=quit;"}, true); code != 0 || err != nil {
		t.Fatal(code, err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}
