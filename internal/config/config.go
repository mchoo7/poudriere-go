// Package config loads trusted local Poudriere shell settings at CLI startup.
// The HTTP server receives only a directory handle.
package config

import (
	"bytes"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

type Options struct {
	// An implicit default ports tree selects make.conf and the options
	// directory, but only an explicit -p selects a poudriere.conf.
	ImplicitTree    bool
	Command         string
	Trace, Errexit  bool
	Etc             string
	Defaults        []string
	Verbose         int
	Jail, Tree, Set string
}

type Limits struct {
	PhaseSeconds          map[string]int
	User, Group, UID, GID string
	MemoryGB              string
	Overrides             map[string]string
	Network               []string
	Files, MemoryBytes    string
	Execution, NoHang     int
	AllowJobs             bool
	JobPackages           []string
}

type MissingConfig struct{ Base string }

func (e MissingConfig) Error() string {
	return fmt.Sprintf("cannot find a readable poudriere.conf in %s or %s", e.Base, filepath.Join(e.Base, "poudriere.d"))
}

type ShellError struct{ *exec.ExitError }

func (e ShellError) Error() string { return "reading poudriere.conf: " + e.ExitError.Error() }
func (e ShellError) Unwrap() error { return e.ExitError }

type InvalidWorkFormat string

func (v InvalidWorkFormat) Error() string {
	return "invalid format for WRKDIR_ARCHIVE_FORMAT: " + string(v)
}

type Settings struct {
	MetadataCache                                     bool
	RunnerEnterDelay, RunnerExitDelay, QueueReadDelay time.Duration
	// Package-base patterns for the original builder failpoints.
	Failpoints                                                                           map[string][]string
	ImagePre, ImagePost                                                                  string
	Colors                                                                               Colors
	HookEnvironment                                                                      []string
	JailParams, JailNetParams, LocalIPArgs, IPArgs                                       []string
	BuildName                                                                            string
	VerboseOptions                                                                       bool
	InteractiveShell, CacheGroup, CacheGID, MFSSize                                      string
	LogsForIgnored                                                                       bool
	SaveWork                                                                             bool
	WorkFormat                                                                           string
	NoForcePackage, NoPackageBuilding                                                    bool
	ProcFS, FdescFS, Linux                                                               bool
	JSONInterval                                                                         time.Duration
	Versionless, SkipRecursive                                                           bool
	OrphanIgnore                                                                         []string
	KeepUnknown, KeepOrphanedDeps                                                        bool
	Immutable                                                                            string
	NullfsPaths                                                                          []string
	DirtyCheck, TrackRemaining, ClassifyFailure, Portlint, NonReproducible, FatalPkgDeps bool
	Hosted                                                                               bool
	DeleteUnqueued                                                                       string
	FlatRepo                                                                             bool
	SVNHost, SVNCommand, GitCommand, GitSSHUser                                          string
	PreserveTimestamp                                                                    bool
	KeepGenerations                                                                      int
	Excludes                                                                             []string
	BuildNameFormat, Hostname, DevFS                                                     string
	Exclusive, Boost, Tmpfs                                                              []string
	TmpfsBlacklist                                                                       []string
	TmpfsScratch                                                                         string
	CacheStatic                                                                          string
	TmpfsLimit                                                                           int
	DenyNetwork, UnrestrictedNetwork, NonFatalQA, TimestampLogs                          bool
	CacheDir, CachePrefix                                                                string
	WorldObjDir                                                                          string
	WorldArgs                                                                            []string
	ImagePool, BERoot, BootFS, SendFlags, Compatibility                                  string
	Binmisc                                                                              string
	ExtraDists                                                                           []string
	NoLib32, NoSrc                                                                       bool
	QemuExecution, QemuNoHang                                                            int
	Restricted, Hash, CheckOptions, CheckDeps                                            bool
	FetchBranch, FetchURL                                                                string
	Force, Whitelist, FetchBlacklist, Blacklist                                          []string

	Base, Data, Registry, URL            string
	Zpool, Zroot                         string
	NoZFS                                bool
	FreeBSDHost, GitPortsURL, GitBaseURL string
	Distfiles, Packages, ResolvConf      string
	Workers, PrepareJobs, BoostValue     int
	Limits                               Limits
	CommitOnFailure, FlavorDefaultAll    bool

	PIDFile, WatchDir, QueueSocket string
	SharedLockDir                  string
	ForceMountHash                 bool
	SigningKey, SigningCommand     string
	RepoFromHost, ListFiles        bool
	RepoFlags, RepoMeta            string
}

// DefaultEtc is set from PREFIX at build time. DESTDIR is only for staging.
var DefaultEtc = "/usr/local/etc"

var variable = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

func ValidVariable(key string) bool { return variable.MatchString(key) }

func (o Options) Files() ([]string, error) {
	base := o.Etc
	if base == "" {
		base = DefaultEtc
	}
	base, err := filepath.Abs(base)
	if err != nil {
		return nil, err
	}
	d := filepath.Join(base, "poudriere.d")
	paths := []string{filepath.Join(base, "poudriere.conf"), filepath.Join(d, "poudriere.conf")}
	for _, name := range []string{o.Jail, o.Tree, o.Set} {
		if strings.ContainsAny(name, "/\x00") || name == ".." {
			return nil, fmt.Errorf("invalid configuration selector %q", name)
		}
	}
	if o.ImplicitTree {
		o.Tree = ""
	}
	for _, prefix := range o.Prefixes() {
		paths = append(paths, filepath.Join(d, prefix+"poudriere.conf"))
	}
	var files []string
	var primary os.FileInfo
	for i, path := range paths {
		st, err := os.Stat(path)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if i == 0 {
			primary = st
		}
		if i == 1 && primary != nil && os.SameFile(primary, st) {
			continue
		}
		files = append(files, path)
	}
	if (o.Etc != "" || o.Command != "" && o.Command != "web") && primary == nil && (len(files) == 0 || files[0] != paths[1]) {
		return nil, MissingConfig{base}
	}
	return files, nil
}

func (o Options) Load() (Settings, error) {
	files, err := o.Files()
	if err != nil {
		return Settings{}, err
	}
	base := o.Etc
	if base == "" {
		base = DefaultEtc
	}
	base, err = filepath.Abs(base)
	if err != nil {
		return Settings{}, err
	}
	d := filepath.Join(base, "poudriere.d")
	// File names are positional arguments. Never interpolate CLI values into
	// shell source. Keep any output from sourced settings off the data stream.
	cmd := exec.Command("/bin/sh", append(o.ShellArgs(readSettings), files...)...)
	cmd.Env = []string{"PATH=/sbin:/bin:/usr/sbin:/usr/bin:/usr/local/sbin:/usr/local/bin", "POUDRIERE_ETC=" + base, "POUDRIERED=" + d, "VERBOSE=" + strconv.Itoa(o.Verbose)}
	seen := make(map[string]bool)
	for _, setting := range append(slices.Clone(o.Defaults), strings.Fields(os.Getenv("POUDRIERE_ENV_INHERIT"))...) {
		key, _, assigned := strings.Cut(setting, "=")
		if !variable.MatchString(key) {
			return Settings{}, fmt.Errorf("invalid -s name %q", key)
		}
		if seen[key] {
			continue
		}
		seen[key] = true
		if !assigned {
			setting = key + "=" + os.Getenv(key)
		}
		cmd.Env = append(cmd.Env, setting)
	}
	cmd.Stderr = os.Stderr
	cmd.ExtraFiles = []*os.File{os.Stdout}
	data, err := cmd.Output()
	if err != nil {
		if e, ok := err.(*exec.ExitError); ok {
			return Settings{}, ShellError{e}
		}
		return Settings{}, fmt.Errorf("reading poudriere.conf: %w", err)
	}
	return decodeSettings(d, data)
}

func decodeSettings(registry string, data []byte) (Settings, error) {
	rawEnv, data, ok := bytes.Cut(data, []byte{0, 0})
	if !ok {
		return Settings{}, fmt.Errorf("missing settings from poudriere.conf")
	}
	var env []string
	for _, v := range bytes.Split(rawEnv, []byte{0}) {
		k, _, _ := strings.Cut(string(v), "=")
		switch k {
		case "PWD", "OLDPWD", "SHLVL", "_":
			continue
		}
		if ValidVariable(k) {
			env = append(env, string(v))
		}
	}
	vals := map[string]string{}
	for _, part := range bytes.Split(data, []byte{0}) {
		if len(part) == 0 {
			continue
		}
		k, v, ok := strings.Cut(string(part), "=")
		if !ok {
			return Settings{}, fmt.Errorf("invalid output from poudriere.conf")
		}
		vals[k] = v
	}
	if err := validateSettings(vals); err != nil {
		return Settings{}, err
	}
	return settings(registry, env, vals), nil
}

func (o Options) Prefixes() []string {
	var names []string
	// Match include_poudriere_confs, from least to most specific.
	for _, parts := range [][]string{
		{o.Set}, {o.Tree}, {o.Jail}, {o.Tree, o.Set}, {o.Jail, o.Tree}, {o.Jail, o.Set}, {o.Jail, o.Tree, o.Set},
	} {
		if !slices.Contains(parts, "") {
			names = append(names, strings.Join(parts, "-")+"-")
		}
	}
	return names
}

func (o Options) Master() string {
	name := o.Jail + "-" + o.Tree
	if o.Set != "" {
		name += "-" + o.Set
	}
	return name
}

func (c Settings) PackageDir(master string) string {
	if c.Packages != "" {
		return c.Packages
	}
	return filepath.Join(c.Data, "packages", master)
}

var pkgVarChar = regexp.MustCompile("[^A-Za-z0-9_]")

// ForPackage returns a private copy so simultaneous builders never modify
// each other's limits. An explicitly empty override clears the global limit.
func (l Limits) ForPackage(base string) Limits {
	suffix := "_" + pkgVarChar.ReplaceAllString(base, "_")
	get := func(key, fallback string) string {
		if value, ok := l.Overrides[key+suffix]; ok {
			return value
		}
		return fallback
	}
	l.Files = get("MAX_FILES", l.Files)
	l.Execution, _ = strconv.Atoi(get("MAX_EXECUTION_TIME", strconv.Itoa(l.Execution)))
	if l.Overrides != nil {
		l.MemoryBytes = get("MAX_MEMORY_BYTES", l.Overrides["MAX_MEMORY_BYTES"])
		if gb, err := strconv.ParseInt(get("MAX_MEMORY", l.MemoryGB), 10, 32); err == nil && gb > 0 {
			l.MemoryBytes = strconv.FormatInt(gb<<30, 10)
		}
	}
	return l
}

// TmpfsFor maps the compound values accepted by poudriere.conf.
func (c Settings) TmpfsFor(kind string) bool {
	return slices.Contains(c.Tmpfs, kind) || slices.Contains(c.Tmpfs, "all") || ((kind == "data" || kind == "wrkdir") && slices.Contains(c.Tmpfs, "yes"))
}

func (c Settings) TmpfsArgs(path string) []string {
	args := []string{"-t", "tmpfs"}
	if c.TmpfsLimit > 0 {
		args = append(args, "-o", fmt.Sprintf("size=%dg", c.TmpfsLimit))
	}
	return append(args, "tmpfs", path)
}
