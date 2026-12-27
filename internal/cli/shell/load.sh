_pd_n=$1
shift
while [ "$_pd_n" -gt 0 ]; do
    if [ "${VERBOSE:-0}" -gt 1 ];then printf '=>> Reading %s\n' "$1";fi
    . "$1"
    shift
    _pd_n=$((_pd_n-1))
done
unset _pd_n
