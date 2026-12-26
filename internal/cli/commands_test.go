package cli

import (
	"os"
	"path/filepath"
	"poudriere/internal/config"
	"strconv"
	"strings"
	"testing"
	"time"
)

func fixture(t *testing.T, root, path, text string) {
	t.Helper()
	name := filepath.Join(root, path)
	if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte(text+"\n"), 0644); err != nil {
		t.Fatal(err)
	}
}
func runFixture(t *testing.T, dir string, args ...string) {
	t.Helper()
	rc, err := Run(t.Context(), append([]string{"-e", dir}, args...))
	if rc != 0 || err != nil {
		t.Fatalf("%v: %d %v", args, rc, err)
	}
}
func TestCleanLogs(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	master := root + "/data/logs/bulk/example-default"
	for i, name := range []string{"old", "recent", "running"} {
		state := "stopped:done:"
		if name == "running" {
			state = "parallel_build:"
		}
		fixture(t, master, name+"/.poudriere.status", state)
		fixture(t, master, name+"/.poudriere.started", strconv.Itoa(100+i))
		fixture(t, master, name+"/.poudriere.jailname", "example")
		fixture(t, master, name+"/.poudriere.ptname", "default")
	}
	fixture(t, root, "keep", "untouched")
	for path, target := range map[string]string{"latest": "running", "latest-done": "old", "old/external": root + "/keep"} {
		if err := os.Symlink(target, master+"/"+path); err != nil {
			t.Fatal(err)
		}
	}
	runFixture(t, root, "logclean", "-n", "-a")
	if _, e := os.Stat(master + "/old"); e != nil {
		t.Fatal(e)
	}
	runFixture(t, root, "logclean", "-y", "-N1", "-jexample", "-z0")
	if _, e := os.Stat(master + "/old"); !os.IsNotExist(e) {
		t.Fatal(e)
	}
	for name, target := range map[string]string{"latest": "running", "latest-done": "recent"} {
		if got, e := os.Readlink(master + "/" + name); e != nil || got != target {
			t.Fatal(got, e)
		}
	}
	if field(root, "keep") != "untouched" {
		t.Fatal("followed an external link")
	}
}

func TestDistcleanAndUnregister(t *testing.T) {
	root := t.TempDir()
	ports := root + "/tree"
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root+"\nDISTFILES_CACHE="+root+"/cache")
	fixture(t, ports, "Makefile", "SUBDIR=misc")
	fixture(t, ports, "misc/name/distinfo", "SHA256 (src/keep) = 01234")
	fixture(t, root, "cache/src/keep", "data")
	fixture(t, root, "cache/stale", "old")
	if e := os.Symlink(ports, root+"/cache/link"); e != nil {
		t.Fatal(e)
	}
	// Unregister checks jls across the host, including concurrent builds
	// using the default ports tree under a different configuration root.
	tree := "distclean" + strconv.Itoa(os.Getpid())
	// Test the registry directly, even on an unprivileged FreeBSD test host.
	// test-daemon-freebsd.sh exercises the real credential-based dispatcher.
	managePorts := func(args ...string) {
		t.Helper()
		if rc, err := manage(t.Context(), config.Options{Etc: root}, "ports", args, false); rc != 0 || err != nil {
			t.Fatal(rc, err)
		}
	}
	managePorts("-c", "-p", tree, "-mnull", "-M", ports)
	runFixture(t, root, "distclean", "-an", "-p", tree)
	if field(root, "cache/stale") != "old" {
		t.Fatal("dry run changed cache")
	}
	runFixture(t, root, "distclean", "-ay", "-p", tree)
	if field(root, "cache/src/keep") != "data" {
		t.Fatal("removed live distfile")
	}
	if _, e := os.Stat(root + "/cache/stale"); !os.IsNotExist(e) {
		t.Fatal(e)
	}
	managePorts("-dy", "-p", tree)
	if field(ports, "Makefile") != "SUBDIR=misc" {
		t.Fatal("deleted imported tree")
	}
}

func TestDaemonConfig(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "d.conf", `# comment
socket "/var/run/sock";
pidfile /var/run/daemon.pid
command bulk { argument "-n" { user 1000 } group 99 }
operation status { user "*" }`)
	cfg, e := readDaemon(root + "/d.conf")
	if e != nil || cfg.socket != "/var/run/sock" || cfg.pid != "/var/run/daemon.pid" || len(cfg.rules) != 3 {
		t.Fatal(cfg, e)
	}
	if cfg.rules[0].argument != "-n" || cfg.rules[0].id != "1000" || !cfg.rules[1].group || cfg.rules[2].name != "status" {
		t.Fatal(cfg)
	}
	fixture(t, root, "d.conf", `command bulk { user "*" `)
	if _, e = readDaemon(root + "/d.conf"); e == nil {
		t.Fatal("accepted incomplete ACL")
	}
	for _, line := range []string{"operation = list; command = bulk;", "command = bulk; log = /tmp/bad;", "command = bulk; arguments = x; operation = quit;"} {
		if parseRequest(line).failure == "" {
			t.Fatal("accepted", line)
		}
	}
}

func TestBuildFlags(t *testing.T) {
	inv, e := parse(strings.Fields("bulk -FkSTw -j example misc/foo"))
	if e != nil {
		t.Fatal(e)
	}
	b, e := parseBuild(inv.Options, inv.command, inv.args)
	if e != nil || !b.original || !b.noRecursive || !b.save || !b.tryBroken || !b.keepGoing {
		t.Fatal(b, e)
	}
}

func TestSchedule(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "daemon.conf", `schedule [ { when: "Thu 17:56:05", format: "%a %T", cmd: { command: ports, arguments: "-l", log: "/var/log/test" } } ]
 operation list { user "root" }`)
	c, e := readDaemon(dir + "/daemon.conf")
	if e != nil {
		t.Fatal(e)
	}
	now := time.Date(2026, 12, 24, 12, 56, 5, 0, time.FixedZone("EST", -5*3600))
	jobs := c.due(now, nil)
	if len(jobs) != 1 || jobs[0].Command != "ports" || jobs[0].Arguments != "-l" || jobs[0].Log != "/var/log/test" || len(c.due(now.Add(time.Second), nil)) != 0 {
		t.Fatal(jobs)
	}
	for _, bad := range []string{`schedule [`, `schedule [ {cmd: { command: version }} ]`, `schedule [ {when:"10", format:"%H", cmd:{command:version,log:"relative"}} ]`} {
		fixture(t, dir, "daemon.conf", bad)
		if _, e = readDaemon(dir + "/daemon.conf"); e == nil {
			t.Error(bad)
		}
	}
}

func TestJailDataCleanup(t *testing.T) {
	dir := t.TempDir()
	c := config.Settings{Data: dir + "/data", Registry: dir + "/registry"}
	for _, j := range []string{"test", "test-extra"} {
		fixture(t, c.Registry, "jails/"+j+"/mnt", dir)
		fixture(t, c.Data, "packages/"+j+"-default/All/demo.pkg", "pkg")
	}
	if err := cleanJail(t.Context(), c, "test", []string{"packages"}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(c.Data + "/packages/test-default"); !os.IsNotExist(err) {
		t.Fatal(err)
	}
	if field(c.Data, "packages/test-extra-default/All/demo.pkg") != "pkg" {
		t.Fatal("removed another jail's data")
	}
}

func TestSourceSelection(t *testing.T) {
	c := config.Settings{GitPortsURL: "git.FreeBSD.org/ports.git", GitSSHUser: "anongit", SVNHost: "svn.FreeBSD.org", GitBaseURL: "host/src.git"}
	for _, tc := range []struct {
		kind, override string
		jail           bool
		want           string
	}{
		{"git+https", "", false, "https://git.FreeBSD.org/ports.git"},
		{"git+ssh", "", false, "ssh://anongit@git.FreeBSD.org/ports.git"},
		{"git+https", "", true, "https://host/src.git"},
		{"svn+ssh", "", true, "svn+ssh://svn.FreeBSD.org/base"},
		{"git+file", "/repo", false, "/repo"},
	} {
		url, e := sourceURL(c, tc.kind, tc.override, tc.jail)
		if e != nil || url != tc.want {
			t.Errorf("%s: got %s %v", tc.kind, url, e)
		}
	}
	if sourceMethod("git", "file:///tmp/repo") != "git+file" || sourceMethod("git", "ssh://example.invalid/src") != "git+ssh" {
		t.Fatal("wrong protocol")
	}
}

func TestDaemonSpecificRules(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "config", `{
  "operation": {"*":{"user":"*"},"quit":{"user":0}},
  "command": {"bulk":{"user":[0,1],"argument":{"-n":{"user":["42",43]},"-j":{"group":7},"*":{"user":11}}}}
 }`)
	c, err := readDaemon(dir + "/config")
	if err != nil {
		t.Fatal(err)
	}
	if !c.permits(42, nil, "operation", "status", "") || c.permits(42, nil, "operation", "quit", "") {
		t.Fatal("wildcard precedence")
	}
	if !c.permits(42, []uint32{7}, "command", "bulk", "-n -j test devel/a") || c.permits(42, nil, "command", "bulk", "-n -j test") || c.permits(11, nil, "command", "bulk", "-n") || c.permits(2, nil, "command", "bulk", "devel/a") {
		t.Fatal("argument access")
	}
	for _, line := range []string{`command=bulk;arguments=-n -j t;keep=true;`, `{command:"bulk"; arguments:"-n -j t"; keep:yes}`, `{"command":"bulk","arguments":"-n -j t","keep":true}`} {
		r := parseRequest(line)
		if !r.keep || r.failure != "" || r.args != "-n -j t" || r.name != "bulk" {
			t.Fatal(line, r)
		}
	}
}

func TestFreeBSDClockFormats(t *testing.T) {
	now := time.Date(2026, 1, 3, 4, 5, 6, 0, time.UTC)
	v, e := scheduleTime("%C|%c|%+|%k|%l|%v|%x|%X|%r|%Ec|%Od|%_m|%-d|%Z", now)
	if e != nil || v != "20|Sat Jan  3 04:05:06 2026|Sat Jan  3 04:05:06 UTC 2026| 4| 4| 3-Jan-2026|01/03/26|04:05:06|04:05:06 AM|Sat Jan  3 04:05:06 2026|03| 1|3|UTC" {
		t.Fatal(v, e)
	}
}

func TestDaemonPersistentErrors(t *testing.T) {
	for _, tc := range []struct {
		body   string
		reason string
	}{
		{"command=bulk; log=/tmp/path; keep=true;", "Client-supplied log paths are not supported"},
		{"keep=yes; command=bulk; arguments=true;", "Expecting a string for the arguments"},
		{"arguments=[]; command=bulk; keep=on;", "Expecting a string for the arguments"},
		{"command=version; COMMAND=bulk; keep=true;", "Invalid request"},
	} {
		if r := parseRequest(tc.body); r.failure != tc.reason || !r.keep || r.kind != "" {
			t.Errorf("%s -> %+v", tc.body, r)
		}
	}
	for _, value := range []string{"false", "1", `"true"`} {
		if r := parseRequest("operation=status;keep=" + value); r.failure != "" || r.keep {
			t.Errorf("%s -> %+v", value, r)
		}
	}
}

func TestDaemonLocalPolicyAndPendingQueue(t *testing.T) {
	dir := t.TempDir()
	fixture(t, dir, "config", `socket "$CURDIR/q"
foreground=yes
command bulk {
.include "$CURDIR/grants"
}`)
	fixture(t, dir, "grants", `user 123; argument "-v" { user 321 }`)
	cfg, err := readDaemon(dir + "/config")
	if err != nil || !cfg.foreground || cfg.socket != dir+"/q" || !cfg.permits(123, nil, "command", "bulk", "") || !cfg.permits(321, nil, "command", "bulk", "-v") {
		t.Fatal(cfg, err)
	}
	if r := parseRequest(`.include "$CURDIR/grants"; command=bulk;`); r.failure == "" {
		t.Fatal("socket accepted an include")
	}
	jobs, err := readPending(`[{command=bulk; arguments=-j t; log=/var/log/build;},{command=version}]`)
	if err != nil || len(jobs) != 2 || jobs[0] != (job{Command: "bulk", Arguments: "-j t", Log: "/var/log/build"}) || jobs[1].Command != "version" {
		t.Fatal(jobs, err)
	}
	for _, bad := range []string{`[{command=bulk;log=../job.log}]`, `{command=bulk}`, `[{command=version},{command=-x}]`} {
		if _, err := readPending(bad); err == nil {
			t.Errorf("accepted %s", bad)
		}
	}
}

func TestFreeBSDNanosecondFormats(t *testing.T) {
	now := time.Date(2026, 1, 3, 4, 5, 6, 7123456, time.UTC)
	got, err := formatTime("%F_%T.%3N-%N-%Q-%%", now, true)
	if err != nil || got != "2026-01-03_04:05:06.007-007123456-Q-%" {
		t.Fatal(got, err)
	}
	got, err = scheduleTime("%N-%3N", now)
	if err != nil || got != "N-3N" {
		t.Fatal(got, err)
	}
}

func TestPkgcleanInvalidSelection(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	fixture(t, root, "poudriere.d/jails/j/arch", "amd64")
	fixture(t, root, "list", "misc/demo")
	for _, args := range [][]string{{"-C", "-f", root + "/list"}, {"-r", "misc/demo"}} {
		code, err := clean(t.Context(), config.Options{Etc: root}, "pkgclean", append([]string{"-j", "j"}, args...))
		if code != 64 {
			t.Errorf("%v: %d %v", args, code, err)
		}
	}
}

func TestCleanLogsSkipsInterruptedBuilds(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	master := root + "/data/logs/bulk/j-default"
	for i, status := range []string{"done", "sigterm", "crashed", "done"} {
		dir := master + "/" + strconv.Itoa(i)
		fixture(t, dir, ".poudriere.status", "stopped:"+status+":")
		fixture(t, dir, ".poudriere.started", strconv.Itoa(i+100))
		fixture(t, dir, ".poudriere.jailname", "j")
		fixture(t, dir, ".poudriere.ptname", "default")
	}
	if err := os.Symlink("3", master+"/latest-done"); err != nil {
		t.Fatal(err)
	}
	runFixture(t, root, "logclean", "-ay", "-B", "3")
	if got, err := os.Readlink(master + "/latest-done"); err != nil || got != "0" {
		t.Fatal(got, err)
	}
}

func TestLogcleanTimeout(t *testing.T) {
	root := t.TempDir()
	fixture(t, root, "poudriere.conf", "NO_ZFS=yes\nBASEFS="+root)
	fixture(t, root, "data/logs/bulk/.keep", "")
	lock, err := lockDir(root + "/data/logs/bulk")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Close()
	if code, err := clean(t.Context(), config.Options{Etc: root}, "logclean", []string{"-an", "-w0"}); code != 124 {
		t.Fatal(code, err)
	}
}
