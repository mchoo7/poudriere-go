package config

import (
	"os/exec"
	"strconv"
	"strings"
	"time"
)

func settings(registry string, env []string, vals map[string]string) Settings {
	integer := func(k string) int { v, _ := strconv.Atoi(vals[k]); return v }
	interval, err := time.ParseDuration(vals["HTML_JSON_UPDATE_INTERVAL"] + "s")
	if err != nil || interval < 0 {
		interval = 2 * time.Second
	}
	immutable := vals["IMMUTABLE_BASE"]
	tmpfs := strings.Fields(vals["USE_TMPFS"])
	keep := 1
	if vals["KEEP_OLD_PACKAGES"] == "yes" {
		keep = integer("KEEP_OLD_PACKAGES_COUNT")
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
		Registry:          registry,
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
		Limits:            buildLimits(vals),
	}
}

func buildLimits(vals map[string]string) Limits {
	integer := func(k string) int { v, _ := strconv.Atoi(vals[k]); return v }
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
	return Limits{Overrides: overrides,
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
		JobPackages:  strings.Fields(vals["ALLOW_MAKE_JOBS_PACKAGES"])}
}
