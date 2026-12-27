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

SHFLAGS=$-
EX_USAGE=64 EX_DATAERR=65 EX_SOFTWARE=70 EX_IOERR=74
ORIGINSPEC_FL_SEP=@ ORIGINSPEC_SP_SEP='~'
FLAVOR_ALL=all FLAVOR_DEFAULT=-
HOOKDIR="$POUDRIERED/hooks"
SAVED_PWD=$PWD
NS=poudriere
TMPFS_WRKDIR=0 TMPFS_DATA=0 TMPFS_LOCALBASE=0 TMPFS_ALL=0
if [ "$(uname -s)" = FreeBSD ];then
    BSDPLATFORM=freebsd
    JAILED=$(sysctl -n security.jail.jailed)
    IPS="$(sysctl -n kern.features.inet 2>/dev/null || echo 0)$(sysctl -n kern.features.inet6 2>/dev/null || echo 0)"
    NULLMOUNT='/sbin/mount -t nullfs'
    NULLFSREF=nullfs
    if [ "$JAILED" = 0 ];then
        JAIL_PARAMS="${JAIL_PARAMS:+$JAIL_PARAMS }allow.chflags allow.sysvipc allow.mlock"
        JAIL_NET_PARAMS="${JAIL_NET_PARAMS:+$JAIL_NET_PARAMS }allow.socket_af allow.raw_sockets"
    fi
fi
