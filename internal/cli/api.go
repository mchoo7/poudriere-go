package cli

import "poudriere/internal/config"

// The local api command accepts a shell program, including functions which
// assign to caller variables. Keep all configuration and caller arguments in
// the same shell, and never interpolate file contents into the program.
const apiShell = config.ShellInit + `
_pd_n=$1
shift
while [ "$_pd_n" -gt 0 ]; do
    if [ "${VERBOSE:-0}" -gt 1 ];then printf '=>> Reading %s\n' "$1";fi
    . "$1"
    shift
    _pd_n=$((_pd_n-1))
done
unset _pd_n
` + config.ShellDefaults + `
: "${POUDRIERE_DATA:=$BASEFS/data}" "${WATCHDIR:=$POUDRIERE_DATA/queue}"
: "${PIDFILE:=$POUDRIERE_DATA/daemon.pid}" "${QUEUE_SOCKET:=/var/run/poudriered.sock}"
: "${BUILDNAME_FORMAT:=%Y-%m-%d_%Hh%Mm%Ss}" "${BUILDNAME:=$(date "+$BUILDNAME_FORMAT")}"
: "${SAVE_WRKDIR:=no}" "${WRKDIR_ARCHIVE_FORMAT=txz}" "${HTML_JSON_UPDATE_INTERVAL:=2}"
: "${USE_PROCFS:=yes}" "${USE_FDESCFS:=yes}" "${COMMIT_PACKAGES_ON_FAILURE:=yes}"
: "${MAX_EXECUTION_TIME:=86400}" "${NOHANG_TIME:=7200}" "${QEMU_MAX_EXECUTION_TIME:=345600}" "${QEMU_NOHANG_TIME:=21600}"
: "${MAX_EXECUTION_TIME_EXTRACT:=3600}" "${MAX_EXECUTION_TIME_PACKAGE:=7200}" "${MAX_EXECUTION_TIME_INSTALL:=3600}" "${MAX_EXECUTION_TIME_DEINSTALL:=3600}"
: "${HTML_TYPE:=inline}"
_pd_stdout=1
` + config.ShellColors + `
: "${ALL:=0}" "${CLEAN:=0}" "${CLEAN_LISTED:=0}" "${QEMU_EMULATING:=0}"
: "${PATCHED_FS_KERNEL:=no}" "${PORTTESTING:=0}" "${PORTTESTING_RECURSIVE:=0}"
: "${DATADIR_NAME:=.p}" "${SHASH_VAR_PREFIX:=sh-}" "${LC_COLLATE:=C}"
DRY_RUN=0 INTERACTIVE_MODE=0
: "${DISTFILES_CACHE:=/nonexistent}" "${SHARED_LOCK_DIR:=/var/run/poudriere}"
: "${IMMUTABLE_BASE:=no}" "${FORCE_MOUNT_HASH:=no}" "${LOIP4:=127.0.0.1}" "${LOIP6:=::1}"
: "${PACKAGE_FETCH_URL:=pkg+http://pkg.FreeBSD.org/\${ABI\}}"
: "${ATOMIC_PACKAGE_REPOSITORY:=yes}" "${KEEP_OLD_PACKAGES:=no}"
: "${PORTTESTING_FATAL:=yes}" "${TRIM_ORPHANED_BUILD_DEPS:=yes}"
: "${PKG_NO_VERSION_FOR_DEPS:=no}" "${SKIP_RECURSIVE_REBUILD:=0}"
: "${PKG_REPRODUCIBLE:=yes}" "${DELETE_UNKNOWN_FILES:=yes}"
: "${HTML_TRACK_REMAINING:=no}" "${GIT_TREE_DIRTY_CHECK:=yes}"
: "${PORTBUILD_UID:=65532}" "${PORTBUILD_GID:=$PORTBUILD_UID}"
NCPU=$(nproc 2>/dev/null || getconf _NPROCESSORS_ONLN 2>/dev/null || echo 1)
case "${PARALLEL_JOBS-}" in ''|*[!0-9]*) PARALLEL_JOBS=$NCPU ;; esac
OVERLAYSDIR=/overlays
: "${TIMESTAMP_FLAGS:=}" "${MAX_MEMORY:=}" "${MAX_MEMORY_BYTES:=}"
: "${GIT_CMD:=$(command -v git || :)}" "${SVN_CMD:=$(command -v svn || command -v svnlite || :)}"
if [ "$(uname -s)" = FreeBSD ]; then : "${HOST_OSVERSION:=$(uname -K)}"; fi

` + registryHelpers + `
cd /tmp
_pd_exit() {
    local status=$1
    case "${SHFLAGS-$-}${SETX_EXIT:-0}" in *x*1) set -x ;; *) set +x ;; esac
    case "$status" in
        0|130|64) : "${ERROR_VERBOSE:=0}" ;;
        *) : "${ERROR_VERBOSE:=1}" ;;
    esac
    if [ "$ERROR_VERBOSE" = 1 ] && [ "${CRASHED:-0}" = 0 ]; then
        echo '[ERROR] Unhandled error!' >&2
    fi
    if [ "${VERBOSE:-0}" -ge 3 ]; then
        printf '[00:00:00] [%s] Dev: Jobs: %s\n' "$$" "$(jobs -l)" >&2
    fi
    if [ "$ERROR_VERBOSE" = 1 ] || [ "${USE_DEBUG:-no}" = yes ]; then
        echo "Exiting with status $status" >&2
    fi
    exit "$status"
}
trap '_pd_exit "$?"' EXIT
if [ "$#" -gt 0 ]; then eval "$@"; else . /dev/stdin; fi
`

// Shared by trusted local api programs and pre/post image scripts.
const registryHelpers = scriptHelpers + `
_pd_name() { case "$1" in ''|.|..|*/*) return 1 ;; esac; }
_pd_read() {
    if [ ! -r "$2" ]; then setvar "$1" ""; return 66; fi
    local _pd_contents
    _pd_contents=$(cat "$2") || return 1
    setvar "$1" "$_pd_contents"
}
_pd_write() {
    local _pd_tmp
    _pd_tmp=$(mktemp "$1.tmp.XXXXXXXX") || return 1
    if printf '%s\n' "$2" >"$_pd_tmp" && chmod 644 "$_pd_tmp" && mv -f "$_pd_tmp" "$1"; then
        return 0
    fi
    rm -f "$_pd_tmp"
    return 1
}
get_data_dir() { printf '%s\n' "$POUDRIERE_DATA"; }
jail_exists() { _pd_name "$1" && [ -d "$POUDRIERED/jails/$1" ]; }
_pd_running() {
    [ -p "$1/stop" ] || return 1
    local _pd_rc=0
    lockf -st 0 3 3<"$1" || _pd_rc=$?
    [ "$_pd_rc" = 75 ]
}
jail_runs() {
    [ "$#" = 1 ] || return 64
    local _pd_master
    for _pd_master in "$POUDRIERE_DATA/.go-running/$1-"*; do
        if _pd_running "$_pd_master"; then return 0; fi
    done
    jls -d name | awk -v prefix="$1-" 'index($0, prefix)==1 {active=1} END {exit !active}'
}
mastername_runs() {
    [ "$#" = 1 ] || return 64
    if _pd_running "$POUDRIERE_DATA/.go-running/$1"; then return 0; fi
    jls -d name | awk -v master="$1" '
        $0 == master {active=1}
        index($0, master "-")==1 && substr($0,length(master)+2) ~ /^(n|job-[0-9]+(-n)?)$/ {active=1}
        END {exit !active}'
}
pkgname_is_valid() { [ "$#" = 1 ] && _pd_name "$1"; }
originspec_encode() {
    [ "$#" = 4 ] || return 64
    setvar "$1" "$2${3:+@$3}${4:+~$4}"
}
originspec_decode() {
    [ "$#" = 4 ] || return 64
    local _pd_base="${1%%~*}" _pd_sub= _pd_fl=
    case "$1" in *~*) _pd_sub=${1#*~} ;; esac
    case "$_pd_base" in *@*) _pd_fl=${_pd_base#*@} ;; esac
    if [ -n "$2" ]; then setvar "$2" "${_pd_base%%@*}"; fi
    if [ -n "$3" ]; then setvar "$3" "$_pd_fl"; fi
    if [ -n "$4" ]; then setvar "$4" "$_pd_sub"; fi
}
porttree_list() {
    local _pd_reg _pd_dir _pd_mnt _pd_method
    _pd_reg="$POUDRIERED/ports"
    [ -d "$_pd_reg" ] || return 0
    find "$_pd_reg/" -mindepth 1 -maxdepth 1 -type d -print | while IFS= read -r _pd_dir; do
        _pget _pd_mnt "${_pd_dir##*/}" mnt || :
        _pget _pd_method "${_pd_dir##*/}" method || :
        printf '%s %s %s\n' "${_pd_dir##*/}" "${_pd_method:--}" "$_pd_mnt"
    done
}
porttree_exists() { _pd_name "$1" && [ -d "$POUDRIERED/ports/$1" ]; }
_attr_get() {
    _pd_name "$2" && _pd_name "$3" && _pd_name "$4" || return 1
    _pd_read "$1" "$POUDRIERED/$2/$3/$4"
}
attr_get() {
    local _pd_value
    _attr_get _pd_value "$@" || return 1
    if [ -n "$_pd_value" ]; then printf '%s\n' "$_pd_value"; fi
}
attr_set() {
    _pd_name "$1" && _pd_name "$2" && _pd_name "$3" || return 1
    local _pd_dir="$POUDRIERED/$1/$2" _pd_key="$3"
    shift 3
    mkdir -p "$_pd_dir" && _pd_write "$_pd_dir/$_pd_key" "$*"
}
jget() { attr_get jails "$@"; }
pget() { attr_get ports "$@"; }
_jget() { _attr_get "$1" jails "$2" "$3"; }
_pget() { _attr_get "$1" ports "$2" "$3"; }
jset() { attr_set jails "$@"; }
pset() { attr_set ports "$@"; }
get_host_arch() {
    local _pd_machine _pd_cpu
    _pd_machine=$(uname -m)
    _pd_cpu=$(uname -p)
    if [ "$_pd_machine" = "$_pd_cpu" ]; then setvar "$1" "$_pd_cpu"
    else setvar "$1" "$_pd_machine.$_pd_cpu"; fi
}
_my_name() { setvar "$1" "$MASTERNAME${MY_BUILDER_ID:+-job-${MY_BUILDER_ID}}"; }
_my_path() {
    if [ -n "${MY_BUILDER_ID-}" ]; then
        setvar "$1" "${MASTERMNTROOT:-$MASTERMNT/..}/$MY_BUILDER_ID"
    else setvar "$1" "$MASTERMNT"; fi
}
_mastermnt() {
    local _pd_max _pd_suffix _pd_id _pd_mnt _pd_rel
    _pd_max=$(awk '$1=="#define" && $2=="MNAMELEN" {print $3; exit}' /usr/include/sys/mount.h 2>/dev/null || :)
    : "${_pd_max:=88}"
    _pd_suffix=/compat/linux/proc
    if [ -n "${NOLINUX-}" ]; then _pd_suffix=/var/db/ports; fi
    _pd_id=$(printf %s "$MASTERNAME" | tr : _)
    _pd_mnt="$POUDRIERE_DATA/.m/$_pd_id/ref"
    if [ "$FORCE_MOUNT_HASH" = yes ] || [ $((${#_pd_mnt} + ${#_pd_suffix})) -ge $((_pd_max-1)) ]; then
        if command -v sha256 >/dev/null 2>&1; then _pd_id=$(sha256 -qs "$MASTERNAME")
        else _pd_id=$(printf %s "$MASTERNAME" | sha256sum); fi
        _pd_id=$(printf %s "$_pd_id" | cut -c1-6)
        _pd_mnt="$POUDRIERE_DATA/.m/$_pd_id/ref"
        if [ $((${#_pd_mnt} + ${#_pd_suffix})) -ge $((_pd_max-1)) ]; then
            echo "[00:00:00] Error: Mountpath '$_pd_mnt' exceeds system MNAMELEN limit of $_pd_max. Unable to mount. Try shortening BASEFS." >&2
            return 1
        fi
        printf '%s[00:00:00] %s%sWarning:%s %s%s\n' "$COLOR_WARN" "$COLOR_RESET" "$COLOR_WARN" "$COLOR_RESET" "MASTERNAME '$MASTERNAME' too long for mounting, using hashed version of '$_pd_id'" "$COLOR_RESET" >&2
    fi
    _pd_rel=$(awk -v p="$PWD" -v m="$_pd_mnt" 'BEGIN {
        n=split(p,a,"/"); k=split(m,b,"/")
        for(i=2; i<=k && i<=n && a[i]==b[i]; i++) {}
        for(j=i;j<=n;j++) if (a[j]!="") printf "../"
        for(j=i;j<=k;j++) printf "%s%s", b[j], (j==k?"":"/")
    }')
    setvar "$1" "$_pd_mnt"
    setvar "${1}ROOT" "${_pd_mnt%/ref}"
    setvar "${1}REL_ABS" "$_pd_mnt"
    setvar "${1}REL" "$_pd_rel"
}
build_url() {
    local _pd_encoded
    if [ -z "${URL_BASE-}" ]; then setvar "$1" ""; return 1; fi
    _pd_encoded=$(printf %s "$BUILDNAME" | sed 's/+/%2b/g')
    setvar "$1" "$URL_BASE/build.html?mastername=$MASTERNAME&build=$_pd_encoded"
}
log_url() {
    if [ -z "${URL_BASE-}" ]; then setvar "$1" ""; return 1; fi
    setvar "$1" "$URL_BASE/data/$MASTERNAME/$BUILDNAME/logs"
}
_log_path_top() { setvar "$1" "$POUDRIERE_DATA/logs/$POUDRIERE_BUILD_TYPE"; }
_log_path_jail() { setvar "$1" "$POUDRIERE_DATA/logs/$POUDRIERE_BUILD_TYPE/$MASTERNAME"; }
_log_path() { setvar "$1" "$POUDRIERE_DATA/logs/$POUDRIERE_BUILD_TYPE/$MASTERNAME/$BUILDNAME"; }
_pd_build_file() {
    _pd_name "$POUDRIERE_BUILD_TYPE" && _pd_name "$MASTERNAME" && _pd_name "$BUILDNAME" || return 1
    local _pd_path
    _log_path _pd_path
    if [ "$#" = 3 ]; then
        _pd_name "$2" && _pd_name "$3" || return 1
        setvar "$1" "$_pd_path/.poudriere.$3.$2"
    else
        _pd_name "$2" || return 1
        setvar "$1" "$_pd_path/.poudriere.$2"
    fi
}
_bget() {
    local _pd_file _pd_dest="$1"
    shift
    _pd_build_file _pd_file "$@" && _pd_read "$_pd_dest" "$_pd_file"
}
bget() {
    local _pd_value
    _bget _pd_value "$@" || return 1
    if [ -n "$_pd_value" ]; then printf '%s\n' "$_pd_value"; fi
}
# The reference bset only writes in bulk and testport processes.
bset() { return 0; }
badd() {
    local _pd_file
    if [ "$#" = 3 ]; then _pd_build_file _pd_file "$1" "$2" || return 1; shift
    else _pd_build_file _pd_file "$1" || return 1; fi
    printf '%s\n' "$2" >>"$_pd_file"
}
_pd_hook_args() {
    case $1 in
        run_hook) _pd_error 70 eargs:120 "run_hook: 3-4 arguments expected:
	Expected: run_hook [-v] hook event args" ;;
        run_hook_file) _pd_error 70 eargs:120 "run_hook_file: 7-8 arguments expected:
	Expected: run_hook_file [-v] hookfile hook event build_url log_url log args" ;;
    esac
}
run_hook() {
    local -
    set +x
    local OPTIND=1 _pd_opt _pd_verbose= _pd_dir _pd_hook _pd_event
    local _pd_build= _pd_logs= _pd_log=
    [ "$#" -ge 2 ] || _pd_hook_args run_hook
    while getopts v _pd_opt; do
        case $_pd_opt in
            v) _pd_verbose=-v ;;
            *) _pd_error 64 run_hook:10 "run_hook: Invalid flag" ;;
        esac
    done
    shift $((OPTIND - 1))
    [ "$#" -ge 2 ] || _pd_hook_args run_hook
    _pd_hook=$1 _pd_event=$2
    shift 2
    build_url _pd_build || :
    log_url _pd_logs || :
    if [ -n "${POUDRIERE_BUILD_TYPE-}" ]; then _log_path _pd_log; fi
    for _pd_dir in "${HOOKDIR:?}" "$HOOKDIR"/plugins/*; do
        run_hook_file $_pd_verbose "$_pd_dir/$_pd_hook.sh" "$_pd_hook" "$_pd_event" "$_pd_build" "$_pd_logs" "$_pd_log" "$@"
    done
}
run_hook_file() {
    local OPTIND=1 _pd_opt _pd_verbose=0 _pd_path _pd_hook _pd_event
    local BUILD_URL LOG_URL LOG
    [ "$#" -ge 6 ] || _pd_hook_args run_hook_file
    while getopts v _pd_opt; do
        case $_pd_opt in
            v) _pd_verbose=1 ;;
            *) _pd_error 64 run_hook_file:11 "run_hook_file: Invalid flag" ;;
        esac
    done
    shift $((OPTIND - 1))
    [ "$#" -ge 6 ] || _pd_hook_args run_hook_file
    _pd_path=$1 _pd_hook=$2 _pd_event=$3 BUILD_URL=$4 LOG_URL=$5 LOG=$6
    shift 6
    [ -f "$_pd_path" ] || return 0
    if [ "$_pd_verbose" = 1 ]; then msg "Running hook $_pd_path for event '$_pd_hook:$_pd_event'"; fi
    (
        cd /tmp || exit 1
        export BUILD_URL LOG_URL LOG POUDRIERE_BUILD_TYPE="${POUDRIERE_BUILD_TYPE-}"
        export POUDRIERED="${POUDRIERED-}" POUDRIERE_DATA="${POUDRIERE_DATA-}"
        export MASTERNAME="${MASTERNAME-}" MASTERMNT="${MASTERMNT-}"
        export MY_JOBID="${MY_BUILDER_ID-}" MY_BUILDER_ID="${MY_BUILDER_ID-}"
        export BUILDNAME="${BUILDNAME-}" JAILNAME="${JAILNAME-}" PTNAME="${PTNAME-}" SETNAME="${SETNAME-}"
        export PACKAGES="${PACKAGES-}" PACKAGES_ROOT="${PACKAGES_ROOT-}" VERBOSE="${VERBOSE:-0}"
        exec /bin/sh "$_pd_path" "$_pd_event" "$@" </dev/null
    ) || _pd_error 1 run_hook_file:58 "Hook $_pd_path for '$_pd_hook:$_pd_event' returned non-zero"
}
`
