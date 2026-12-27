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
