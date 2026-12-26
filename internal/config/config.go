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
	const read = ShellInit + `
for file do
    if [ "${VERBOSE:-0}" -gt 1 ];then printf '=>> Reading %s\n' "$file" >&3;fi
    . "$file" >&3
done
` + ShellDefaults + `
_pd_stdout=3
` + ShellColors + `
# Preserve exports, including -s defaults, for the local hook shell.
# Neither this environment nor config file output enters HTTP responses.
/usr/bin/env -0
printf '\000'
set | while IFS='=' read -r name rest; do
 case "$name" in
    *[!a-zA-Z0-9_]*) continue ;;
    MAX_MEMORY_*|MAX_EXECUTION_TIME_*|MAX_FILES_*)
        eval "value=\${$name-}"
        printf '%s=%s\000' "$name" "$value" ;;
 esac
done
printf '%s\000' \
    "COLOR_RESET=$COLOR_RESET" "COLOR_ERROR=$COLOR_ERROR" "COLOR_WARN=$COLOR_WARN" "COLOR_DRY_MODE=$COLOR_DRY_MODE" \
    "COLOR_PORT=$COLOR_PORT" "COLOR_SUCCESS=$COLOR_SUCCESS" "COLOR_FAIL=$COLOR_FAIL" "COLOR_IGNORE=$COLOR_IGNORE" \
    "COLOR_SKIP=$COLOR_SKIP" "COLOR_FETCHED=$COLOR_FETCHED" "COLOR_PHASE=$COLOR_PHASE" \
    "ATOMIC_PACKAGE_REPOSITORY=${ATOMIC_PACKAGE_REPOSITORY:-yes}" "KEEP_OLD_PACKAGES=${KEEP_OLD_PACKAGES:-no}" "KEEP_OLD_PACKAGES_COUNT=${KEEP_OLD_PACKAGES_COUNT:-5}" \
    "LOCAL_MTREE_EXCLUDES=${LOCAL_MTREE_EXCLUDES-}" "BUILDNAME=${BUILDNAME-}" "BUILDNAME_FORMAT=${BUILDNAME_FORMAT:-%Y-%m-%d_%Hh%Mm%Ss}" "BUILDER_HOSTNAME=${BUILDER_HOSTNAME-}" "DEVFS_RULESET=${DEVFS_RULESET:-4}" \
    "DISALLOW_NETWORKING=${DISALLOW_NETWORKING:-no}" "RESTRICT_NETWORKING=${RESTRICT_NETWORKING:-yes}" "TIMESTAMP_LOGS=${TIMESTAMP_LOGS:-no}" \
    "MUTUALLY_EXCLUSIVE_BUILD_PACKAGES=${MUTUALLY_EXCLUSIVE_BUILD_PACKAGES-}" "PRIORITY_BOOST=${PRIORITY_BOOST-}" "PRIORITY_BOOST_VALUE=${PRIORITY_BOOST_VALUE:-99}" "PORTTESTING_FATAL=${PORTTESTING_FATAL:-yes}" \
    "FP_BUILD_QUEUE_RUNNER_ENTER_SLEEP=${FP_BUILD_QUEUE_RUNNER_ENTER_SLEEP-}" "FP_BUILD_QUEUE_RUNNER_EXIT_SLEEP=${FP_BUILD_QUEUE_RUNNER_EXIT_SLEEP-}" \
    "FP_BUILD_QUEUE_POST_READ=${FP_BUILD_QUEUE_POST_READ-}" \
    "FP_BUILD_PKG_ERR_PKGNAMES=${FP_BUILD_PKG_ERR_PKGNAMES-}" "FP_BUILD_PKG_TRAP_PKGNAMES=${FP_BUILD_PKG_TRAP_PKGNAMES-}" \
    "FP_BUILD_PKG_SETE_PKGNAMES=${FP_BUILD_PKG_SETE_PKGNAMES-}" "FP_BUILD_PKG_EXIT_PKGNAMES=${FP_BUILD_PKG_EXIT_PKGNAMES-}" \
    "USE_PORTLINT=${USE_PORTLINT:-no}" "PKG_REPRODUCIBLE=${PKG_REPRODUCIBLE:-yes}" "BAD_PKGNAME_DEPS_ARE_FATAL=${BAD_PKGNAME_DEPS_ARE_FATAL:-no}" \
    "PORTS_METADATA_CACHE=${PORTS_METADATA_CACHE:-no}" "GIT_TREE_DIRTY_CHECK=${GIT_TREE_DIRTY_CHECK:-yes}" "HTML_TRACK_REMAINING=${HTML_TRACK_REMAINING:-no}" "DETERMINE_BUILD_FAILURE_REASON=${DETERMINE_BUILD_FAILURE_REASON:-yes}" \
    "PKG_NO_VERSION_FOR_DEPS=${PKG_NO_VERSION_FOR_DEPS:-no}" "SKIP_RECURSIVE_REBUILD=${SKIP_RECURSIVE_REBUILD:-0}" "ORPHAN_SHLIB_REBUILD_IGNORELIST=${ORPHAN_SHLIB_REBUILD_IGNORELIST-}" \
    "DELETE_UNKNOWN_FILES=${DELETE_UNKNOWN_FILES:-yes}" "TRIM_ORPHANED_BUILD_DEPS=${TRIM_ORPHANED_BUILD_DEPS:-yes}" \
    "NULLFS_PATHS=${NULLFS_PATHS-}" "IMMUTABLE_BASE=${IMMUTABLE_BASE-}" \
    "TMPFS_BLACKLIST=${TMPFS_BLACKLIST-}" "TMPFS_BLACKLIST_TMPDIR=${TMPFS_BLACKLIST_TMPDIR-}" "CCACHE_STATIC_PREFIX=${CCACHE_STATIC_PREFIX-}" \
    "MAKEOBJDIRPREFIX=${MAKEOBJDIRPREFIX-}" "USE_TMPFS=${USE_TMPFS:-no}" "TMPFS_LIMIT=${TMPFS_LIMIT-}" "MAKEWORLDARGS=${MAKEWORLDARGS-}" \
    "CCACHE_DIR=${CCACHE_DIR-}" "CCACHE_GROUP=$CCACHE_GROUP" "CCACHE_GID=${CCACHE_GID:-$PORTBUILD_GID}" "CCACHE_JAIL_PREFIX=${CCACHE_JAIL_PREFIX:-/ccache}" \
    "PRE_BUILD_SCRIPT=${PRE_BUILD_SCRIPT-}" "POST_BUILD_SCRIPT=${POST_BUILD_SCRIPT-}" \
    "ZFS_POOL_NAME=${ZFS_POOL_NAME-}" "ZFS_BEROOT_NAME=${ZFS_BEROOT_NAME-}" "ZFS_BOOTFS_NAME=${ZFS_BOOTFS_NAME-}" "ZFS_SEND_FLAGS=${ZFS_SEND_FLAGS-}" "ZFS_COMPATIBILITY=${ZFS_COMPATIBILITY-}" \
    "BINMISC=${BINMISC:-/usr/sbin/binmiscctl}" "EXTRA_DISTS=${EXTRA_DISTS:-}" "NO_SRC=${NO_SRC:-no}" "NO_LIB32=${NO_LIB32:-no}" "QEMU_MAX_EXECUTION_TIME=${QEMU_MAX_EXECUTION_TIME:-345600}" "QEMU_NOHANG_TIME=${QEMU_NOHANG_TIME:-21600}" \
    "NO_RESTRICTED=${NO_RESTRICTED:-no}" "PKG_HASH=${PKG_HASH:-no}" "FORCE_REBUILD_PACKAGES=${FORCE_REBUILD_PACKAGES-}" \
    "PACKAGE_FETCH_BRANCH=${PACKAGE_FETCH_BRANCH-}" "PACKAGE_FETCH_URL=${PACKAGE_FETCH_URL-}" "PACKAGE_FETCH_WHITELIST=${PACKAGE_FETCH_WHITELIST-*}" \
    "PACKAGE_FETCH_BLACKLIST=${PACKAGE_FETCH_BLACKLIST-}" "BLACKLIST=${BLACKLIST-}" "CHECK_CHANGED_OPTIONS=$CHECK_CHANGED_OPTIONS" "CHECK_CHANGED_DEPS=${CHECK_CHANGED_DEPS:-yes}" \
    "LOGS_FOR_IGNORED=${LOGS_FOR_IGNORED-}" "SAVE_WRKDIR=${SAVE_WRKDIR:-no}" "WRKDIR_ARCHIVE_FORMAT=${WRKDIR_ARCHIVE_FORMAT-txz}" \
    "NO_FORCE_PACKAGE=${NO_FORCE_PACKAGE-}" "NO_PACKAGE_BUILDING=${NO_PACKAGE_BUILDING-}" \
    "JAIL_PARAMS=${JAIL_PARAMS-}" "JAIL_NET_PARAMS=${JAIL_NET_PARAMS-}" "LOCALIPARGS=$LOCALIPARGS" "IPARGS=$IPARGS" \
    "USE_PROCFS=${USE_PROCFS:-yes}" "USE_FDESCFS=${USE_FDESCFS:-yes}" "NOLINUX=${NOLINUX-}" \
    "BASEFS=${BASEFS:-/usr/local/poudriere}" "ZPOOL=${ZPOOL-}" "ZROOTFS=${ZROOTFS:-/poudriere}" \
    "FREEBSD_HOST=${FREEBSD_HOST:-https://download.freebsd.org}" \
    "SVN_HOST=${SVN_HOST:-svn.FreeBSD.org}" "SVN_CMD=${SVN_CMD:-svn}" "GIT_CMD=${GIT_CMD:-git}" "FREEBSD_GIT_SSH_USER=${FREEBSD_GIT_SSH_USER-anongit}" "PRESERVE_TIMESTAMP=${PRESERVE_TIMESTAMP:-no}" \
    "GIT_PORTSURL=${GIT_PORTSURL:-${GIT_URL:-git.FreeBSD.org/ports.git}}" "GIT_BASEURL=${GIT_BASEURL:-git.FreeBSD.org/src.git}" \
    "PIDFILE=${PIDFILE-}" "WATCHDIR=${WATCHDIR-}" "PKG_REPO_SIGNING_KEY=${PKG_REPO_SIGNING_KEY-}" "SIGNING_COMMAND=${SIGNING_COMMAND-}" \
    "PKG_REPO_FROM_HOST=${PKG_REPO_FROM_HOST:-no}" "PKG_REPO_FLAGS=${PKG_REPO_FLAGS-}" "PKG_REPO_LIST_FILES=${PKG_REPO_LIST_FILES:-no}" "PKG_REPO_META_FILE=${PKG_REPO_META_FILE-}" \
    "RESOLV_CONF=$RESOLV_CONF" "INTERACTIVE_SHELL=$INTERACTIVE_SHELL" "MFSSIZE=${MFSSIZE-}" \
    "DATA=${POUDRIERE_DATA:-${BASEFS:-/usr/local/poudriere}/data}" \
    "URL_BASE=${URL_BASE-}" "HTML_TYPE=${HTML_TYPE:-inline}" "HTML_JSON_UPDATE_INTERVAL=${HTML_JSON_UPDATE_INTERVAL:-2}" "DELETE_UNQUEUED_PACKAGES=${DELETE_UNQUEUED_PACKAGES:-no}" "DISTFILES_CACHE=${DISTFILES_CACHE-}" \
    "PARALLEL_JOBS=${PARALLEL_JOBS-}" "NO_ZFS=${NO_ZFS-}" \
    "QUEUE_SOCKET=${QUEUE_SOCKET:-/var/run/poudriered.sock}" "SHARED_LOCK_DIR=${SHARED_LOCK_DIR:-/var/run/poudriere}" "FORCE_MOUNT_HASH=${FORCE_MOUNT_HASH:-no}" \
    "PACKAGES=${PACKAGES-}" "PREPARE_PARALLEL_JOBS=${PREPARE_PARALLEL_JOBS-}" \
    "BUILD_AS_NON_ROOT=${BUILD_AS_NON_ROOT:-yes}" "PORTBUILD_USER=${PORTBUILD_USER:-nobody}" "PORTBUILD_UID=${PORTBUILD_UID:-65532}" \
    "PORTBUILD_GROUP=${PORTBUILD_GROUP:-${PORTBUILD_USER:-nobody}}" "PORTBUILD_GID=${PORTBUILD_GID:-${PORTBUILD_UID:-65532}}" "ALLOW_NETWORKING_PACKAGES=${ALLOW_NETWORKING_PACKAGES-}" \
    "MAX_MEMORY=${MAX_MEMORY-}" "MAX_MEMORY_BYTES=${MAX_MEMORY_BYTES-}" \
    "MAX_FILES=${MAX_FILES:-8192}" "MAX_EXECUTION_TIME=${MAX_EXECUTION_TIME:-86400}" \
    "MAX_EXECUTION_TIME_EXTRACT=${MAX_EXECUTION_TIME_EXTRACT:-3600}" "MAX_EXECUTION_TIME_PACKAGE=${MAX_EXECUTION_TIME_PACKAGE:-7200}" \
    "MAX_EXECUTION_TIME_INSTALL=${MAX_EXECUTION_TIME_INSTALL:-3600}" "MAX_EXECUTION_TIME_DEINSTALL=${MAX_EXECUTION_TIME_DEINSTALL:-3600}" \
    "NOHANG_TIME=${NOHANG_TIME:-7200}" "ALLOW_MAKE_JOBS=${ALLOW_MAKE_JOBS-}" \
    "ALLOW_MAKE_JOBS_PACKAGES=${ALLOW_MAKE_JOBS_PACKAGES-pkg ccache}" \
    "COMMIT_PACKAGES_ON_FAILURE=${COMMIT_PACKAGES_ON_FAILURE:-yes}" \
    "FLAVOR_DEFAULT_ALL=${FLAVOR_DEFAULT_ALL:-no}"`
	cmd := exec.Command("/bin/sh", append(o.ShellArgs(read), files...)...)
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
	if vals["DATA"] == "" {
		return Settings{}, fmt.Errorf("missing data directory")
	}
	integer := func(k string) int { v, _ := strconv.Atoi(vals[k]); return v }
	interval, err := time.ParseDuration(vals["HTML_JSON_UPDATE_INTERVAL"] + "s")
	if err != nil || interval < 0 {
		interval = 2 * time.Second
	}
	switch vals["WRKDIR_ARCHIVE_FORMAT"] {
	case "tar", "tgz", "tbz", "txz", "tzst":
	default:
		return Settings{}, InvalidWorkFormat(vals["WRKDIR_ARCHIVE_FORMAT"])
	}
	immutable := vals["IMMUTABLE_BASE"]
	tmpfs := strings.Fields(vals["USE_TMPFS"])
	if raw := vals["TMPFS_LIMIT"]; raw != "" {
		if n, e := strconv.Atoi(raw); e != nil || n < 0 {
			return Settings{}, fmt.Errorf("invalid TMPFS_LIMIT: %s", raw)
		}
	}
	memory := vals["MAX_MEMORY_BYTES"]
	if gb := integer("MAX_MEMORY"); gb > 0 {
		memory = strconv.FormatInt(int64(gb)<<30, 10)
	}
	overrides := map[string]string{}
	for k, v := range vals {
		if strings.HasPrefix(k, "MAX_") {
			overrides[k] = v
		}
	}
	var user string
	if vals["BUILD_AS_NON_ROOT"] == "yes" {
		user = vals["PORTBUILD_USER"]
	}
	keep := 1
	if vals["KEEP_OLD_PACKAGES"] == "yes" {
		keep = integer("KEEP_OLD_PACKAGES_COUNT")
		if keep < 1 {
			return Settings{}, fmt.Errorf("invalid KEEP_OLD_PACKAGES_COUNT")
		}
	}
	if strings.Contains(vals["FREEBSD_HOST"], "_PROTO_") || strings.Contains(vals["FREEBSD_HOST"], "_CHANGE_THIS_") {
		vals["FREEBSD_HOST"] = "https://download.FreeBSD.org"
	}
	if vals["SVN_CMD"] == "svn" {
		if _, e := exec.LookPath("svn"); e != nil {
			if _, e = exec.LookPath("svnlite"); e == nil {
				vals["SVN_CMD"] = "svnlite"
			}
		}
	}
	return Settings{
		HookEnvironment: env,
		ImagePre:        vals["PRE_BUILD_SCRIPT"], ImagePost: vals["POST_BUILD_SCRIPT"],
		Colors: Colors{
			Reset: vals["COLOR_RESET"], Error: vals["COLOR_ERROR"], Warn: vals["COLOR_WARN"], Dry: vals["COLOR_DRY_MODE"],
			Port: vals["COLOR_PORT"], Success: vals["COLOR_SUCCESS"], Fail: vals["COLOR_FAIL"], Ignore: vals["COLOR_IGNORE"],
			Skip: vals["COLOR_SKIP"], Fetched: vals["COLOR_FETCHED"], Phase: vals["COLOR_PHASE"],
		},
		JailParams: strings.Fields(vals["JAIL_PARAMS"]), JailNetParams: strings.Fields(vals["JAIL_NET_PARAMS"]),
		LocalIPArgs: strings.Fields(vals["LOCALIPARGS"]), IPArgs: strings.Fields(vals["IPARGS"]),
		FlatRepo:            vals["ATOMIC_PACKAGE_REPOSITORY"] != "yes",
		SVNHost:             vals["SVN_HOST"],
		SVNCommand:          vals["SVN_CMD"],
		GitCommand:          vals["GIT_CMD"],
		GitSSHUser:          vals["FREEBSD_GIT_SSH_USER"],
		PreserveTimestamp:   vals["PRESERVE_TIMESTAMP"] == "yes",
		KeepGenerations:     keep,
		Excludes:            strings.Fields(vals["LOCAL_MTREE_EXCLUDES"]),
		BuildName:           vals["BUILDNAME"],
		BuildNameFormat:     vals["BUILDNAME_FORMAT"],
		Hostname:            vals["BUILDER_HOSTNAME"],
		DevFS:               vals["DEVFS_RULESET"],
		Exclusive:           strings.Fields(vals["MUTUALLY_EXCLUSIVE_BUILD_PACKAGES"]),
		Boost:               strings.Fields(vals["PRIORITY_BOOST"]),
		BoostValue:          integer("PRIORITY_BOOST_VALUE"),
		DenyNetwork:         vals["DISALLOW_NETWORKING"] == "yes",
		UnrestrictedNetwork: vals["RESTRICT_NETWORKING"] == "no",
		NonFatalQA:          vals["PORTTESTING_FATAL"] == "no",
		TimestampLogs:       vals["TIMESTAMP_LOGS"] == "yes",
		Tmpfs:               tmpfs,
		TmpfsBlacklist:      strings.Fields(vals["TMPFS_BLACKLIST"]),
		TmpfsScratch:        vals["TMPFS_BLACKLIST_TMPDIR"],
		CacheStatic:         vals["CCACHE_STATIC_PREFIX"],
		TmpfsLimit:          integer("TMPFS_LIMIT"),
		WorldObjDir:         vals["MAKEOBJDIRPREFIX"],
		WorldArgs:           strings.Fields(vals["MAKEWORLDARGS"]),
		CacheDir:            vals["CCACHE_DIR"],
		CachePrefix:         vals["CCACHE_JAIL_PREFIX"],
		ImagePool:           vals["ZFS_POOL_NAME"],
		BERoot:              vals["ZFS_BEROOT_NAME"],
		BootFS:              vals["ZFS_BOOTFS_NAME"],
		SendFlags:           vals["ZFS_SEND_FLAGS"],
		Compatibility:       vals["ZFS_COMPATIBILITY"],
		Binmisc:             vals["BINMISC"],
		NoLib32:             vals["NO_LIB32"] == "yes",
		ExtraDists:          strings.Fields(vals["EXTRA_DISTS"]),
		NoSrc:               vals["NO_SRC"] == "yes",
		QemuExecution:       integer("QEMU_MAX_EXECUTION_TIME"),
		QemuNoHang:          integer("QEMU_NOHANG_TIME"),
		Restricted:          vals["NO_RESTRICTED"] != "no",
		Hash:                vals["PKG_HASH"] != "no",
		Force:               strings.Fields(vals["FORCE_REBUILD_PACKAGES"]),
		FetchBranch:         vals["PACKAGE_FETCH_BRANCH"],
		FetchURL:            vals["PACKAGE_FETCH_URL"],
		Whitelist:           strings.Fields(vals["PACKAGE_FETCH_WHITELIST"]),
		FetchBlacklist:      strings.Fields(vals["PACKAGE_FETCH_BLACKLIST"]),
		Blacklist:           strings.Fields(vals["BLACKLIST"]),
		CheckOptions:        vals["CHECK_CHANGED_OPTIONS"] != "no",
		VerboseOptions:      vals["CHECK_CHANGED_OPTIONS"] == "verbose",
		CacheGroup:          vals["CCACHE_GROUP"], CacheGID: vals["CCACHE_GID"],
		InteractiveShell: vals["INTERACTIVE_SHELL"], MFSSize: vals["MFSSIZE"],
		CheckDeps:        vals["CHECK_CHANGED_DEPS"] != "no",
		RepoFromHost:     vals["PKG_REPO_FROM_HOST"] == "yes",
		ListFiles:        vals["PKG_REPO_LIST_FILES"] == "yes",
		RepoFlags:        vals["PKG_REPO_FLAGS"],
		RepoMeta:         vals["PKG_REPO_META_FILE"],
		Base:             vals["BASEFS"],
		Zpool:            vals["ZPOOL"],
		Zroot:            vals["ZROOTFS"],
		FreeBSDHost:      vals["FREEBSD_HOST"],
		GitPortsURL:      vals["GIT_PORTSURL"],
		GitBaseURL:       vals["GIT_BASEURL"],
		PIDFile:          vals["PIDFILE"],
		WatchDir:         vals["WATCHDIR"],
		SigningKey:       vals["PKG_REPO_SIGNING_KEY"],
		SigningCommand:   vals["SIGNING_COMMAND"],
		ResolvConf:       vals["RESOLV_CONF"],
		Data:             vals["DATA"],
		KeepUnknown:      vals["DELETE_UNKNOWN_FILES"] != "yes",
		Versionless:      vals["PKG_NO_VERSION_FOR_DEPS"] != "no",
		SkipRecursive:    vals["SKIP_RECURSIVE_REBUILD"] == "1",
		OrphanIgnore:     strings.Fields(vals["ORPHAN_SHLIB_REBUILD_IGNORELIST"]),
		KeepOrphanedDeps: vals["TRIM_ORPHANED_BUILD_DEPS"] != "yes",
		Immutable:        immutable, NullfsPaths: strings.Fields(vals["NULLFS_PATHS"]),
		Portlint:         vals["USE_PORTLINT"] == "yes",
		NonReproducible:  vals["PKG_REPRODUCIBLE"] != "yes",
		RunnerEnterDelay: time.Duration(integer("FP_BUILD_QUEUE_RUNNER_ENTER_SLEEP")) * time.Second,
		RunnerExitDelay:  time.Duration(integer("FP_BUILD_QUEUE_RUNNER_EXIT_SLEEP")) * time.Second,
		QueueReadDelay:   time.Duration(integer("FP_BUILD_QUEUE_POST_READ")) * time.Second,
		Failpoints: map[string][]string{
			"err":  strings.Fields(vals["FP_BUILD_PKG_ERR_PKGNAMES"]),
			"trap": strings.Fields(vals["FP_BUILD_PKG_TRAP_PKGNAMES"]),
			"sete": strings.Fields(vals["FP_BUILD_PKG_SETE_PKGNAMES"]),
			"exit": strings.Fields(vals["FP_BUILD_PKG_EXIT_PKGNAMES"]),
		},
		FatalPkgDeps:      vals["BAD_PKGNAME_DEPS_ARE_FATAL"] == "yes",
		JSONInterval:      interval,
		LogsForIgnored:    vals["LOGS_FOR_IGNORED"] == "yes",
		SaveWork:          vals["SAVE_WRKDIR"] != "no",
		WorkFormat:        vals["WRKDIR_ARCHIVE_FORMAT"],
		NoForcePackage:    vals["NO_FORCE_PACKAGE"] != "",
		NoPackageBuilding: vals["NO_PACKAGE_BUILDING"] != "",
		Linux:             vals["NOLINUX"] == "",
		FdescFS:           vals["USE_FDESCFS"] == "yes",
		ProcFS:            vals["USE_PROCFS"] == "yes",
		TrackRemaining:    vals["HTML_TRACK_REMAINING"] == "yes",
		ClassifyFailure:   vals["DETERMINE_BUILD_FAILURE_REASON"] == "yes",
		MetadataCache:     vals["PORTS_METADATA_CACHE"] == "yes",
		DirtyCheck:        vals["GIT_TREE_DIRTY_CHECK"] != "no",
		Hosted:            vals["HTML_TYPE"] == "hosted",
		DeleteUnqueued:    vals["DELETE_UNQUEUED_PACKAGES"],
		URL:               strings.TrimSuffix(vals["URL_BASE"], "/"),
		Registry:          d,
		Distfiles:         vals["DISTFILES_CACHE"],
		QueueSocket:       vals["QUEUE_SOCKET"],
		SharedLockDir:     vals["SHARED_LOCK_DIR"],
		ForceMountHash:    vals["FORCE_MOUNT_HASH"] == "yes",
		Packages:          vals["PACKAGES"],
		Workers:           integer("PARALLEL_JOBS"),
		PrepareJobs:       integer("PREPARE_PARALLEL_JOBS"),
		NoZFS:             vals["NO_ZFS"] != "",
		CommitOnFailure:   vals["COMMIT_PACKAGES_ON_FAILURE"] == "yes",
		FlavorDefaultAll:  vals["FLAVOR_DEFAULT_ALL"] == "yes",
		Limits: Limits{Overrides: overrides,
			PhaseSeconds: map[string]int{"extract": integer("MAX_EXECUTION_TIME_EXTRACT"), "package": integer("MAX_EXECUTION_TIME_PACKAGE"), "install": integer("MAX_EXECUTION_TIME_INSTALL"), "deinstall": integer("MAX_EXECUTION_TIME_DEINSTALL")},
			MemoryGB:     vals["MAX_MEMORY"],
			User:         user,
			Group:        vals["PORTBUILD_GROUP"],
			UID:          vals["PORTBUILD_UID"],
			GID:          vals["PORTBUILD_GID"],
			Network:      strings.Fields(vals["ALLOW_NETWORKING_PACKAGES"]),
			Files:        vals["MAX_FILES"],
			MemoryBytes:  memory,
			Execution:    integer("MAX_EXECUTION_TIME"),
			NoHang:       integer("NOHANG_TIME"),
			AllowJobs:    vals["ALLOW_MAKE_JOBS"] == "yes",
			JobPackages:  strings.Fields(vals["ALLOW_MAKE_JOBS_PACKAGES"])},
	}, nil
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
