: "${POUDRIERE_DATA:=$BASEFS/data}" "${WATCHDIR:=$POUDRIERE_DATA/queue}"
: "${PIDFILE:=$POUDRIERE_DATA/daemon.pid}"
: "${BUILDNAME:=$(date "+$BUILDNAME_FORMAT")}"
_pd_stdout=1
