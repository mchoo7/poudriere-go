_pd_error() {
    printf 'Error: poudriere.conf: %s\n' "$2" >&2
    exit "$1"
}
_pd_warn() {
    printf '=>> \033[0;0mWarning:\033[0;0m %s\033[0;0m\n' "$1" >&2
}
if [ "$0" != poudriere ]; then
    if [ -z "${NO_ZFS-}" ]; then
        if ! lsvfs zfs >/dev/null 2>&1 || [ -z "$(zpool list -H -o name 2>/dev/null)" ]; then
            NO_ZFS=yes
        elif [ -z "${ZPOOL-}" ]; then
            _pd_error 1 "ZPOOL variable is not set"
        fi
    fi
    [ -n "${BASEFS-}" ] || _pd_error 1 "set BASEFS to the base directory"
    if [ -z "${NO_ZFS-}" ]; then
        zpool list "$ZPOOL" >/dev/null 2>&1 || _pd_error 1 "no such zpool: $ZPOOL"
        : "${ZROOTFS=/poudriere}"
        case "$ZROOTFS" in [!/]*) _pd_error 1 "ZROOTFS should start with a /" ;; esac
        if [ -z "${POUDRIERE_DATA-}" ];then
            # Look up a pre-existing data dataset by its original property.
            POUDRIERE_DATA=$(zfs list -rHt filesystem -o poudriere:type,mountpoint "$ZPOOL$ZROOTFS" 2>/dev/null | awk -F '\t' '$1=="data" && !dir {dir=$2} END {print dir}') || :
            if [ -z "$POUDRIERE_DATA" ];then
                POUDRIERE_DATA=$(zfs get -H -o value mountpoint "$ZPOOL$ZROOTFS/data" 2>/dev/null) || POUDRIERE_DATA=
            fi
            case "$POUDRIERE_DATA" in /*) ;; *) POUDRIERE_DATA= ;; esac
        fi
    fi
fi
: "${USE_TMPFS:=no}"
if [ -n "${MFSSIZE-}" ] && [ "$USE_TMPFS" != no ]; then
    _pd_error 64 "cannot combine USE_TMPFS and MFSSIZE"
fi
for _pd_opt in $USE_TMPFS; do
    case "$_pd_opt" in
        no) ;;
        yes) TMPFS_WRKDIR=1 TMPFS_DATA=1 ;;
        data) TMPFS_DATA=1 ;;
        all) TMPFS_ALL=1 ;;
        localbase) TMPFS_LOCALBASE=1 ;;
        image) TMPFS_IMAGE=1 ;;
        wrkdir) TMPFS_WRKDIR=1 ;;
        *) _pd_error 1 "invalid USE_TMPFS value: $_pd_opt (expected wrkdir, data, all, yes, no, localbase or image)" ;;
    esac
done
unset _pd_opt
if [ "$TMPFS_ALL" = 1 ];then TMPFS_WRKDIR=0 TMPFS_DATA=0 TMPFS_LOCALBASE=0;fi
if [ -n "${MUTABLE_BASE-}" ] && [ -z "${IMMUTABLE_BASE-}" ]; then
    case "$MUTABLE_BASE" in
        no) IMMUTABLE_BASE=yes ;;
        yes) IMMUTABLE_BASE=no ;;
        schg|nullfs) IMMUTABLE_BASE=$MUTABLE_BASE ;;
        *) _pd_error 1 "invalid MUTABLE_BASE value: $MUTABLE_BASE" ;;
    esac
    _pd_warn "MUTABLE_BASE=$MUTABLE_BASE is deprecated. Change to IMMUTABLE_BASE=$IMMUTABLE_BASE"
fi
case "${IMMUTABLE_BASE-}" in
    yes) IMMUTABLE_BASE=schg ;;
    no|schg|nullfs|'') ;;
    *) _pd_error 1 "invalid IMMUTABLE_BASE value: $IMMUTABLE_BASE" ;;
esac
if [ "$0" != poudriere ] && [ "${WRKDIR_ARCHIVE_FORMAT+set}" ]; then
    case "$WRKDIR_ARCHIVE_FORMAT" in
        tar|tgz|tbz|txz|tzst) ;;
        *) _pd_error 1 "invalid format for WRKDIR_ARCHIVE_FORMAT: $WRKDIR_ARCHIVE_FORMAT" ;;
    esac
fi
: "${PORTBUILD_UID:=65532}" "${PORTBUILD_GID:=$PORTBUILD_UID}"
: "${PORTBUILD_USER:=nobody}" "${PORTBUILD_GROUP:=$PORTBUILD_USER}"
: "${CCACHE_GROUP:=$PORTBUILD_GROUP}" "${CCACHE_DIR_NON_ROOT_SAFE:=no}"
: "${CCACHE_JAIL_PREFIX:=/ccache}"
if [ -n "${CCACHE_DIR-}" ] && [ "$CCACHE_DIR_NON_ROOT_SAFE" = no ]; then
    if [ "${BUILD_AS_NON_ROOT-}" = yes ]; then
        _pd_warn "BUILD_AS_NON_ROOT and CCACHE_DIR are potentially incompatible.  Disabling BUILD_AS_NON_ROOT"
        _pd_warn "Either disable one or, set CCACHE_DIR_NON_ROOT_SAFE=yes and do the following procedure _on the host_."
        cat >&2 <<EOF

## Summary of https://ccache.dev/manual/3.7.11.html#_sharing_a_cache
# pw groupadd portbuild -g 65532
# pw useradd portbuild -u 65532 -g portbuild -d /nonexistent -s /usr/sbin/nologin
# pw groupmod -n portbuild -m root
# echo "umask = 0002" >> ${CCACHE_DIR:?}/ccache.conf
# find ${CCACHE_DIR:?}/ -type d -exec chmod 2775 {} +
# find ${CCACHE_DIR:?}/ -type f -exec chmod 0664 {} +
# chown -R :portbuild ${CCACHE_DIR:?}/
# chmod 1777 ${CCACHE_DIR:?}/tmp

## If a separate group is wanted:
# pw groupadd ccache -g 65531
# pw groupmod -n cacche -m root
# chown -R :ccache ${CCACHE_DIR:?}/

## poudriere.conf
CCACHE_DIR_NON_ROOT_SAFE=yes
CCACHE_GROUP=ccache
CCACHE_GID=65531
EOF
        _pd_error 65 'BUILD_AS_NON_ROOT + CCACHE_DIR manual action required.'
    fi
    : "${BUILD_AS_NON_ROOT:=no}"
fi
unset -f _pd_error _pd_warn
: "${LOIP4:=127.0.0.1}" "${LOIP6:=::1}"
case "${IPS:-11}" in
    10) IPARGS="ip4=inherit"; LOCALIPARGS="ip4.addr=$LOIP4" ;;
    01) IPARGS="ip6=inherit"; LOCALIPARGS="ip6.addr=$LOIP6" ;;
    *) IPARGS="ip4=inherit ip6=inherit"; LOCALIPARGS="ip4.addr=$LOIP4 ip6.addr=$LOIP6" ;;
esac
: "${DISTFILES_CACHE:=/nonexistent}"
if [ -d "${BASEFS-}" ];then BASEFS=$(realpath "$BASEFS");fi
if [ -d "${POUDRIERE_DATA-}" ];then POUDRIERE_DATA=$(realpath "$POUDRIERE_DATA");fi
: "${BUILD_AS_NON_ROOT:=yes}"
: "${CHECK_CHANGED_OPTIONS:=verbose}" "${CHECK_CHANGED_DEPS:=yes}"
: "${FREEBSD_SVN_HOST:=svn.FreeBSD.org}" "${SVN_HOST:=$FREEBSD_SVN_HOST}"
: "${FREEBSD_GIT_HOST:=git.FreeBSD.org}" "${GIT_HOST:=$FREEBSD_GIT_HOST}"
: "${FREEBSD_GIT_BASEURL:=$FREEBSD_GIT_HOST/src.git}" "${FREEBSD_GIT_PORTSURL:=$FREEBSD_GIT_HOST/ports.git}"
: "${GIT_BASEURL:=$FREEBSD_GIT_BASEURL}" "${GIT_PORTSURL:=${GIT_URL:-$FREEBSD_GIT_PORTSURL}}"
: "${FREEBSD_HOST:=https://download.FreeBSD.org}" "${FREEBSD_GIT_SSH_USER=anongit}"
: "${RESOLV_CONF=/etc/resolv.conf}" "${INTERACTIVE_SHELL:=sh}"
: "${BAD_PKGNAME_DEPS_ARE_FATAL:=no}" "${NO_RESTRICTED:=no}" "${FLAVOR_DEFAULT_ALL:=no}"
: "${ALLOW_MAKE_JOBS_PACKAGES=pkg ccache}" "${FORCE_REBUILD_PACKAGES=}"
: "${DELETE_UNQUEUED_PACKAGES:=no}" "${DETERMINE_BUILD_FAILURE_REASON:=yes}"
: "${USE_TMPFS:=no}" "${DEVFS_RULESET:=4}" "${BINMISC:=/usr/sbin/binmiscctl}"
: "${TIMESTAMP_LOGS:=no}" "${PRIORITY_BOOST_VALUE:=99}" "${MAX_FILES:=8192}"
: "${RESTRICT_NETWORKING:=yes}" "${DISALLOW_NETWORKING:=no}"
: "${KEEP_OLD_PACKAGES_COUNT:=5}" "${PKG_REPO_LIST_FILES:=no}" "${PKG_HASH:=no}"
: "${PACKAGE_FETCH_WHITELIST=*}" "${NULLFS_PATHS:=/rescue /usr/share /usr/tests /usr/lib32}"
