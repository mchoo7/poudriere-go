package config

// Colors is empty when either output stream is redirected and the user
// has not requested forced color. Each invocation has its own palette.
type Colors struct {
	Reset, Error, Warn, Dry, Port, Success, Fail, Ignore, Skip, Fetched, Phase string
}

const colorCodes = `
_pd_esc=$(printf '\033')
COLOR_RESET="${_pd_esc}[0;0m"
COLOR_RED="${_pd_esc}[0;31m"
COLOR_GREEN="${_pd_esc}[0;32m"
COLOR_CYAN="${_pd_esc}[0;36m"
COLOR_DARK_GRAY="${_pd_esc}[1;30m"
COLOR_LIGHT_GREEN="${_pd_esc}[1;32m"
COLOR_LIGHT_BLUE="${_pd_esc}[1;34m"
COLOR_YELLOW="${_pd_esc}[1;33m"
COLOR_LIGHT_MAGENTA="${_pd_esc}[1;35m"
unset _pd_esc
`

// Load captures the shell's stdout for configuration. The original stdout
// is available on descriptor 3. The api command keeps it on descriptor 1.
const ShellColors = `
: "${USE_COLORS:=yes}"
if [ -z "${FORCE_COLORS-}" ] && { ! [ -t "$_pd_stdout" ] || ! [ -t 2 ]; }; then USE_COLORS=no; fi
unset _pd_stdout
if [ "$USE_COLORS" = no ]; then
    COLOR_LIGHT_BLUE= COLOR_DEBUG= COLOR_RESET= COLOR_ERROR= COLOR_WARN= COLOR_DRY_MODE= COLOR_PORT= COLOR_SUCCESS=
    COLOR_FAIL= COLOR_IGNORE= COLOR_SKIP= COLOR_FETCHED= COLOR_PHASE=
    COLOR_RED= COLOR_GREEN= COLOR_CYAN= COLOR_DARK_GRAY= COLOR_LIGHT_GREEN= COLOR_YELLOW= COLOR_LIGHT_MAGENTA=
else
    : "${COLOR_DEBUG:=$COLOR_LIGHT_BLUE}" "${COLOR_ERROR:=$COLOR_RED}" "${COLOR_WARN:=$COLOR_YELLOW}" "${COLOR_DRY_MODE:=$COLOR_GREEN}"
    : "${COLOR_PORT:=$COLOR_CYAN}" "${COLOR_SUCCESS:=$COLOR_GREEN}" "${COLOR_FAIL:=$COLOR_RED}"
    : "${COLOR_IGNORE:=$COLOR_DARK_GRAY}" "${COLOR_SKIP:=$COLOR_YELLOW}" "${COLOR_FETCHED:=$COLOR_LIGHT_GREEN}" "${COLOR_PHASE:=$COLOR_LIGHT_MAGENTA}"
fi
`
