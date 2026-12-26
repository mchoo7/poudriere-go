#!/bin/sh
# Run the imported tests unchanged. The reference installation supplies
# the private test shell and assertions for both sides, never a fallback
# for commands in the candidate. Keep separate jails, registries and logs.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" -ge 4 ] || { echo "usage: $0 reference candidate base.txz distfiles-dir [test.sh ...]" >&2; exit 64; }
old=$(realpath "$1")
new=$(realpath "$2")
base=$(realpath "$3")
cache=$(realpath "$4")
shift 4
[ "$old" != "$new" ] && [ -x "$old" ] && [ -x "$new" ] && [ -d "$cache" ] || exit 64
am_abs_top_srcdir=$(realpath "$(dirname "$0")/..")
export am_abs_top_srcdir
cd "$am_abs_top_srcdir/test"
if [ "$#" -eq 0 ]; then set -- bulk-*.sh testport-*.sh; fi
for casefile do
    case "$casefile" in */*|*..*) exit 64 ;; bulk-*.sh|testport-*.sh) test -f "$casefile" ;; *) exit 64 ;; esac
done
work=$(mktemp -d /var/tmp/pdu.XXXXXX)
echo "Using $work"
export SCRIPTPREFIX="${old%/bin/*}/share/poudriere" THISDIR="$PWD"
export SH="${old%/bin/*}/libexec/poudriere/sh"
export PATH="${SH%/*}:$PATH"
test -x "$SH"
case ${TEST_NUMS-} in *[!0-9\ ]*) exit 64 ;; esac
run_case() (
    export SCRIPTNAME=$1
    key=$1
    if [ "$#" = 2 ]; then
        export TEST_NUMS=$2
        key=$1.$2
    fi
    status=0
    "$SH" "$1" >"$root/$key.log" 2>&1 || status=$?
    echo "$key $status" >>"$root/results"
    echo "$side $key $status"
)
run_cases() (
    side=$1
    export POUDRIEREPATH="$2"
    shift 2
    root=$work/$side
    export am_abs_top_builddir=$root BASEFS=$root/b TMPDIR=$root/tmp DISTFILES_CACHE=$root/distfiles
    mkdir -p "$root/j" "$BASEFS/etc/poudriere.d" "$TMPDIR" "$DISTFILES_CACHE"
    tar -xf "$base" -C "$root/j"
    cp -R "$cache/." "$DISTFILES_CACHE"
    printf 'BASEFS=%s\nNO_ZFS=yes\nDISTFILES_CACHE=%s\n' "$BASEFS" "$DISTFILES_CACHE" >"$BASEFS/etc/poudriere.d/poudriere.conf"
    # common.bulk.sh derives its jail name from the absolute build directory.
    jail="poudriere-test-$(uname -p)-$(realpath "$root" | sha256 | cut -c1-6)"
    "$old" -e "$BASEFS/etc" jail -c -j "$jail" -v 14.5-RELEASE -m null -M "$root/j"
    for testfile do
        case "$testfile" in
        bulk-build-ulimits.sh|testport-build-ulimits.sh)
            # These scripts retain EXPECTED_FAILED from the previous
            # iteration. Run each of their eight settings in a fresh shell.
            for num in ${TEST_NUMS:-1 2 3 4 5 6 7 8}; do
                run_case "$testfile" "$num"
            done
            ;;
        *) run_case "$testfile" ;;
        esac
    done
)
run_cases reference "$old" "$@" &
pid=$!
run_cases candidate "$new" "$@" &
candidate_pid=$!
result=0
wait "$candidate_pid" || result=1
wait "$pid" || result=1
for side in reference candidate; do
    test "$(wc -l <"$work/$side/results")" -ge "$#" || result=1
done
diff -u "$work/reference/results" "$work/candidate/results" || result=1
if grep -v ' 0$' "$work/reference/results" "$work/candidate/results"; then result=1; fi
exit "$result"
