package cli

// Only api and image scripts run user-provided shell programs. Keep helpers
// that return results into the caller's variables in that same interpreter.
const scriptHelpers = `
if ! command -v setvar >/dev/null 2>&1; then
    setvar() {
        _pd_variable "$1" || return 1
        eval "$1=\$2"
    }
fi
_pd_variable() { case "$1" in ''|[0-9]*|*[!a-zA-Z0-9_]*) return 1 ;; esac; }
isset() {
    _pd_variable "$1" && eval "[ -n \"\${$1+x}\" ]"
}
getvar() {
    local _pd_value
    case "${2-}" in ''|-) ;; *) _pd_variable "$2" || return 1 ;; esac
    if ! isset "$1"; then
        case "${2-}" in ''|-) ;; *) unset "$2" ;; esac
        return 1
    fi
    eval "_pd_value=\${$1}"
    case "${2-}" in ''|-) printf '%s\n' "$_pd_value" ;; *) setvar "$2" "$_pd_value" ;; esac
}
_pd_started=$(date +%s)
_pd_stamp() {
    local _pd_elapsed=$(($(date +%s) - _pd_started))
    printf '[%02d:%02d:%02d] ' "$((_pd_elapsed / 3600))" "$((_pd_elapsed / 60 % 60))" "$((_pd_elapsed % 60))"
}
msg_n() { _pd_stamp; printf '%s' "$*"; }
msg() { msg_n "$@"; printf '\n'; }
_pd_notice() {
    local _pd_color=$1 _pd_label=$2
    shift 2
    { printf '%s' "$_pd_color"; _pd_stamp
      printf '%s%s%s:%s %s%s\n' "${COLOR_RESET-}" "$_pd_color" "$_pd_label" "${COLOR_RESET-}" "$*" "${COLOR_RESET-}"
    } >&2
}
msg_warn() { _pd_notice "${COLOR_WARN-}" Warning "$@"; }
msg_error() { _pd_notice "${COLOR_ERROR-}" Error "$@"; }
msg_verbose() { if [ "${VERBOSE:-0}" -gt 0 ]; then msg "$@"; fi; }
msg_debug() { if [ "${VERBOSE:-0}" -gt 1 ]; then _pd_notice "${COLOR_DEBUG-}" Debug "$@"; fi; }
_pd_error() {
    local _pd_rc=$1 _pd_where=$2
    shift 2
    CRASHED=1 ERROR_VERBOSE=0
    msg_error "$0:$_pd_where:$*"
    exit "$_pd_rc"
}
err() {
    if [ "$#" -lt 2 ]; then
        CRASHED=1 ERROR_VERBOSE=0
        msg_error "err expects 3 arguments: exit_number \"message\": actual: '$(($# + 1))': $0:1${*:+ $*}"
        exit 70
    fi
    local _pd_status=$1
    shift
    _pd_error "$_pd_status" 1 "$@"
}
have_hook() {
    [ "$#" = 1 ] || _pd_error 70 eargs:117 "have_hook: 1 argument expected:
	Expected: have_hook hookname"
    local _pd_dir
    for _pd_dir in "${HOOKDIR:?}" "$HOOKDIR"/plugins/*; do
        if [ -r "$_pd_dir/$1.sh" ]; then return 0; fi
    done
    return 1
}
`
