package config

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestShellSettings(t *testing.T) {
	dir := t.TempDir()
	d := filepath.Join(dir, "poudriere.d")
	if err := os.Mkdir(d, 0755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CUSTOM", "hello world")
	base := dir + "/poudriere.conf"
	if err := os.WriteFile(base, []byte(`[ "$CUSTOM" = "hello world" ] && BASEFS="$DEFAULT/base"`), 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(base, d+"/poudriere.conf"); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"s", "p", "j", "p-s", "j-p", "j-s", "j-p-s"} {
		if err := os.WriteFile(d+"/"+k+"-poudriere.conf", []byte("BASEFS=\"$BASEFS/"+k+"\"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	o := Options{Etc: dir, Jail: "j", Tree: "p", Set: "s", Defaults: []string{"CUSTOM", "DEFAULT=/my dir"}}
	c, err := o.Load()
	if err != nil || c.Data != "/my dir/base/s/p/j/p-s/j-p/j-s/j-p-s/data" {
		t.Fatal(c, err)
	}
	o.Jail = "../elsewhere"
	if _, err := o.Load(); err == nil {
		t.Fatal("accepted path")
	}
}

func TestFirstDefaultAndPortOverrides(t *testing.T) {
	base := t.TempDir()
	reg := filepath.Join(base, "poudriere.d")
	if err := os.MkdirAll(reg+"/hooks/plugins/extra", 0755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(base+"/poudriere.conf", []byte("BASEFS=$FROM\nMAX_MEMORY=2\nMAX_FILES=300\n"), 0644); err != nil {
		t.Fatal(err)
	}
	o := Options{Etc: base, Jail: "j", Tree: "p", Set: "s", Defaults: []string{"FROM=/first", "FROM=/second"}}
	cfg, err := o.Load()
	if err != nil || cfg.Data != "/first/data" || cfg.Limits.MemoryBytes != "2147483648" || cfg.Limits.Files != "300" || !cfg.CommitOnFailure {
		t.Fatal(cfg, err)
	}
	for _, prefix := range []string{"", "j-", "p-s-", "j-p-s-", "hooks/plugins/extra/"} {
		if err := os.WriteFile(reg+"/"+prefix+"make.conf", []byte("DEVELOPER=yes\nPROFILE+="+prefix+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink("make.conf", reg+"/p-make.conf"); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"options", "p-options", "j-p-options", "j-s-options"} {
		if err := os.Mkdir(reg+"/"+name, 0755); err != nil {
			t.Fatal(err)
		}
	}
	data, path, err := o.PortSettings(reg)
	if err != nil || path != reg+"/j-s-options" || string(data) != "PROFILE+=\n\nPROFILE+=j-\n\nPROFILE+=p-s-\n\nPROFILE+=j-p-s-\n\nPROFILE+=hooks/plugins/extra/\n\n" {
		t.Fatal(path, string(data), err)
	}
}

func TestPackageLimitOverrides(t *testing.T) {
	base := t.TempDir()
	text := "MAX_MEMORY=2\nMAX_MEMORY_my_port=\nMAX_MEMORY_BYTES_my_port=1024\nMAX_FILES_my_port=\nMAX_EXECUTION_TIME_my_port=24\nPORTBUILD_USER=user\nPORTBUILD_UID=9999\nALLOW_NETWORKING_PACKAGES='net-*'\n"
	if err := os.WriteFile(base+"/poudriere.conf", []byte(text), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := (Options{Etc: base}).Load()
	if err != nil {
		t.Fatal(err)
	}
	l := cfg.Limits.ForPackage("my-port")
	if l.Files != "" || l.MemoryBytes != "1024" || l.Execution != 24 || l.User != "user" || l.Group != "user" || l.GID != "9999" || len(l.Network) != 1 {
		t.Fatalf("%+v", l)
	}
	other := cfg.Limits.ForPackage("other")
	if other.MemoryBytes != "2147483648" || other.Files != "8192" || other.Execution != 86400 {
		t.Fatalf("%+v", other)
	}
}

func TestUpdateInterval(t *testing.T) {
	dir := t.TempDir()
	for setting, want := range map[string]int64{"": 2000, "0": 0, "0.125": 125, "12": 12000} {
		if err := os.WriteFile(dir+"/poudriere.conf", []byte("HTML_JSON_UPDATE_INTERVAL="+setting+"\n"), 0644); err != nil {
			t.Fatal(err)
		}
		c, err := (Options{Etc: dir}).Load()
		if err != nil || c.JSONInterval.Milliseconds() != want {
			t.Fatal(setting, c.JSONInterval, err)
		}
	}
}

func TestBuildPhaseSettings(t *testing.T) {
	dir := t.TempDir()
	o := Options{Etc: dir, Defaults: []string{"BUILDNAME=job-3", "WRKDIR_ARCHIVE_FORMAT=tbz", "MAX_EXECUTION_TIME_EXTRACT=28"}}
	if err := os.WriteFile(dir+"/poudriere.conf", []byte(`
SAVE_WRKDIR=yes
LOGS_FOR_IGNORED=yes
NO_FORCE_PACKAGE=1
NO_PACKAGE_BUILDING=yes
USE_FDESCFS=no
USE_PROCFS=no
NOLINUX=yes
MAX_EXECUTION_TIME_EXTRACT=18
MAX_EXECUTION_TIME_PACKAGE=24
MAX_EXECUTION_TIME_INSTALL=6
MAX_EXECUTION_TIME_DEINSTALL=5
PORTTESTING_FATAL=no
COMMIT_PACKAGES_ON_FAILURE=no
`), 0644); err != nil {
		t.Fatal(err)
	}
	cfg, err := o.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.SaveWork || !cfg.LogsForIgnored || cfg.WorkFormat != "tbz" || cfg.BuildName != "job-3" || !cfg.NonFatalQA || cfg.CommitOnFailure {
		t.Fatal(cfg)
	}
	if !cfg.NoForcePackage || !cfg.NoPackageBuilding || cfg.FdescFS || cfg.ProcFS || cfg.Linux {
		t.Fatal(cfg)
	}
	for phase, want := range map[string]int{"extract": 18, "package": 24, "install": 6, "deinstall": 5} {
		if got := cfg.Limits.ForPackage("foo").PhaseSeconds[phase]; got != want {
			t.Errorf("%s limit got %d, want %d", phase, got, want)
		}
	}
	o.Defaults = []string{"WRKDIR_ARCHIVE_FORMAT=../unsafe"}
	if _, err := o.Load(); err != InvalidWorkFormat("../unsafe") {
		t.Fatal(err)
	}
}

func TestCommandShellAndImplicitTree(t *testing.T) {
	d := t.TempDir()
	if err := os.Mkdir(d+"/poudriere.d", 0755); err != nil {
		t.Fatal(err)
	}
	for path, contents := range map[string]string{
		"poudriere.conf": `
NO_ZFS=yes
BASEFS=/base
false
RESOLV_CONF=
FREEBSD_GIT_HOST=git.local
CCACHE_GROUP=cache
CCACHE_GID=2834
INTERACTIVE_SHELL=/bin/ksh
`,
		"poudriere.d/default-poudriere.conf": "BASEFS=/explicit\n",
	} {
		if err := os.WriteFile(filepath.Join(d, path), []byte(contents), 0644); err != nil {
			t.Fatal(err)
		}
	}
	o := Options{Etc: d, Command: "status", Tree: "default", ImplicitTree: true}
	c, err := o.Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Data != "/base/data" || c.ResolvConf != "" || c.GitPortsURL != "git.local/ports.git" || c.GitBaseURL != "git.local/src.git" || c.CacheGroup != "cache" || c.CacheGID != "2834" || c.InteractiveShell != "/bin/ksh" || !c.CheckOptions || !c.VerboseOptions {
		t.Fatalf("unexpected shell defaults: %+v", c)
	}
	o.ImplicitTree = false
	if c, err := o.Load(); err != nil || c.Data != "/explicit/data" {
		t.Fatal(c.Data, err)
	}
	o.Errexit = true
	for _, cmd := range []string{"status", "bulk"} {
		o.Command = cmd
		_, err := o.Load()
		if se, ok := err.(ShellError); !ok || se.ExitCode() != 1 {
			t.Fatal(cmd, err)
		}
		o.Errexit = false
	}
	o.Trace = true
	if o.ShellArgs("true")[0] != "-x" {
		t.Fatal("shell trace flag missing")
	}
}

func TestMasterMount(t *testing.T) {
	c := Settings{Data: "/data", Linux: true}
	short := "/data/.m/foo_bar/ref"
	limit := len(short+"/compat/linux/proc") + 1
	if got := c.masterMount("foo:bar", limit+1); got != short {
		t.Fatal(got)
	}
	if got := c.masterMount("foo:bar", limit); got != "/data/.m/a765a8/ref" {
		t.Fatal(got)
	}
	c.Linux = false
	if got := c.masterMount("foo:bar", limit); got != short {
		t.Fatal(got)
	}
	c.ForceMountHash = true
	if got := c.MasterMount("foo:bar"); got != "/data/.m/a765a8/ref" {
		t.Fatal(got)
	}
}

func TestUnsetAndEmptyShellDefaults(t *testing.T) {
	dir := t.TempDir()
	for _, tc := range []struct {
		settings, format string
		invalid          bool
	}{
		{"", "txz", false},
		{"WRKDIR_ARCHIVE_FORMAT=", "", true},
		{"WRKDIR_ARCHIVE_FORMAT=tgz", "tgz", false},
	} {
		if err := os.WriteFile(dir+"/poudriere.conf", []byte("export COMMIT_PACKAGES_ON_FAILURE=\nBUILDNAME_FORMAT=\n"+tc.settings+"\n"), 0600); err != nil {
			t.Fatal(err)
		}
		c, err := (Options{Etc: dir}).Load()
		if tc.invalid {
			if _, ok := err.(InvalidWorkFormat); !ok {
				t.Fatalf("empty archive format: %v", err)
			}
			continue
		}
		if err != nil || !c.CommitOnFailure || c.WorkFormat != tc.format || c.BuildNameFormat != "%Y-%m-%d_%Hh%Mm%Ss" || !slices.Contains(c.HookEnvironment, "COMMIT_PACKAGES_ON_FAILURE=") {
			t.Fatalf("defaults or exported environment changed (%q, %v)", tc.settings, err)
		}
	}
}
