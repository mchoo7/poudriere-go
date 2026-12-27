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
