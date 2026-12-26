#!/bin/sh
# Run as root only on a disposable FreeBSD machine. The input is an
# existing jail template, optionally backed by a named ZFS dataset.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" -ge 2 ] && [ "$#" -le 3 ] || { echo "usage: $0 binary jail-template [dataset]" >&2; exit 64; }
bin=$(realpath "$1")
base=$(realpath "$2")
[ "$base" != / ] && [ -x "$base/usr/bin/make" ] || exit 64
work=$(mktemp -d /var/tmp/poudriere-go.XXXXXX)
# Keep the directory on failure. Never remove a live mount.
echo "Using $work"
etc=$work/etc
reg=$etc/poudriere.d
mkdir -p "$reg/jails/test" "$reg/ports/default" "$reg/hooks" "$work/data" \
    "$work/distfiles" "$work/ports/Mk" "$work/ports/misc"
echo "$base" >"$reg/jails/test/mnt"
echo "$work/ports" >"$reg/ports/default/mnt"
echo "BASEFS=$work" >"$etc/poudriere.conf"
echo "DISTFILES_CACHE=$work/distfiles" >>"$etc/poudriere.conf"
if [ "$#" = 3 ]; then
    [ "$(zfs get -H -o value mountpoint "$3")" = "$base" ]
    echo "$3" >"$reg/jails/test/fs"
    echo "ZPOOL=${3%%/*}" >>"$etc/poudriere.conf"
else
    echo "NO_ZFS=yes" >>"$etc/poudriere.conf"
fi
cat >"$reg/hooks/bulk.sh" <<'HOOK'
echo "$MASTERNAME $BUILDNAME $@" >> "$POUDRIERE_DATA/hooks"
HOOK
cp "$reg/hooks/bulk.sh" "$reg/hooks/pkgbuild.sh"
mkdir -p "$reg/hooks/plugins/a"
cat >"$reg/hooks/jail.sh" <<'HOOK'
set -eu
test "$MASTERMNT" = "$POUDRIERE_DATA/.m/$MASTERNAME/ref"
test -d "$MASTERMNT/usr/ports"
case $1 in
mount) test "$2" = "$MASTERMNT"; echo mounted >"$MASTERMNT/etc/reference-marker" ;;
start) echo 'HOOK_PROFILE=inherited' >>"$MASTERMNT/etc/make.conf" ;;
stop) test "$(cat "$MASTERMNT/etc/reference-marker")" = mounted ;;
esac
echo "$MASTERNAME $BUILDNAME jail $1" >> "$POUDRIERE_DATA/hooks"
HOOK
cat >"$reg/hooks/plugins/a/builder.sh" <<'HOOK'
set -eu
test "$MASTERMNT" = "$POUDRIERE_DATA/.m/$MASTERNAME/ref"
test -d "$MASTERMNT/usr/ports"
test "$3" = "$POUDRIERE_DATA/.m/$MASTERNAME/$2"
test -d "$3/usr/ports"
test "$2" = "$MY_BUILDER_ID"
test "$2" = "$MY_JOBID"
if [ "$1" = start ]; then
    test "$(cat "$3/etc/reference-marker")" = mounted
    test "$(cat "$3/etc/planner-marker")" = gathered
    test "$(cat "$3/etc/builder-marker")" = ready
    test ! -e "$3/etc/late-marker"
    test -d "$3/.p/tmp" && test -d "$3/.p/var/run"
    if [ "$BUILDNAME" = first ]; then
        test "$(cat "$3/var/db/ports/hook-options")" = private
        test "$(df -T "$3/.p" | awk 'NR==2{print $2}')" = tmpfs
    fi
    echo private >"$3/etc/reference-marker"
fi
echo "$BUILDNAME builder $1 $2" >> "$POUDRIERE_DATA/hooks"
HOOK
for hook in gather_port_vars compute_deps generate_queue delete_old_pkgs start_builders build_queue; do
    cat >"$reg/hooks/$hook.sh" <<'HOOK'
set -eu
case "$(basename "$0"):$1" in
    gather_port_vars.sh:stop) echo gathered >"$MASTERMNT/etc/planner-marker" ;;
    start_builders.sh:start)
        echo ready >"$MASTERMNT/etc/builder-marker"
        if [ "$BUILDNAME" = first ]; then echo private >"$MASTERMNT/var/db/ports/hook-options"; fi ;;
    build_queue.sh:start) echo late >"$MASTERMNT/etc/late-marker" ;;
esac
echo "$BUILDNAME $(basename "$0") $1" >> "$POUDRIERE_DATA/hooks"
HOOK
done
echo 'TEST_PROFILE=ok' >"$reg/test-default-make.conf"
touch "$work/ports/Mk/bsd.port.mk"
echo 'SUBDIR=misc' >"$work/ports/Makefile"
echo 'SUBDIR=lib app' >"$work/ports/misc/Makefile"
for port in lib app slow fail blocked ignored private badqa consumer; do
    mkdir "$work/ports/misc/$port"
    {
        echo "PORTNAME=$port"
        case $port in
            app) echo 'BUILD_DEPENDS=lib:misc/lib@small' ;;
            lib) echo 'FLAVORS=small large'; echo 'FLAVOR?=small' ;;
            blocked) echo 'BUILD_DEPENDS=fail:misc/fail' ;;
            consumer) echo 'BUILD_DEPENDS=badqa:misc/badqa' ;;
            ignored) echo 'IGNORE=unsupported' ;;
            private) echo 'RESTRICTED=do not distribute' ;;
        esac
        cat <<'PORT'
WRKDIR=${WRKDIRPREFIX}/usr/ports/misc/${PORTNAME}/work
PKGNAME=${PORTNAME}${FLAVOR:U}-1
check-plist:
.if ${PORTNAME} == badqa
	@false
.endif
stage stage-qa:
	@echo ${.TARGET}
package:
	@test "${TEST_PROFILE}" = ok
	@test "${HOOK_PROFILE}" = inherited
.if ${PORTNAME} == slow
	@sleep 30
.elif ${PORTNAME} == fail
	@mkdir -p ${WRKDIR}
	@echo "failure output" >${WRKDIR}/output
	@echo "unrelated" >/wrkdirs/extra
	@false
.endif
	@mkdir -p ${PACKAGES}/All
	@echo ${PKGNAME} >${PACKAGES}/All/${PKGNAME}.pkg
PORT
    } >"$work/ports/misc/$port/Makefile"
done
run_builder() {
    "$bin" -e "$etc" "$@"
}
# A build may not mutate another worker's inputs or publish unrelated files.
cat >>"$work/ports/misc/app/Makefile" <<'PORT'
	@echo tampered >${PACKAGES}/All/libsmall-1.pkg
	@echo stray >${PACKAGES}/All/stray-1.pkg
PORT
run_builder -s IMMUTABLE_BASE=nullfs -s USE_TMPFS=yes -s 'TMPFS_BLACKLIST=app' -s "TMPFS_BLACKLIST_TMPDIR=$work/scratch" bulk -aNjtest -B first -J2:2
test -z "$(ls -A "$work/scratch")"
for hook in gather_port_vars compute_deps generate_queue delete_old_pkgs start_builders build_queue; do
    grep -q "^first $hook.sh start$" "$work/data/hooks"
    grep -q "^first $hook.sh stop$" "$work/data/hooks"
done
awk '
    /^first start_builders.sh start$/ { starting=1 }
    /^first builder start / && starting { started[$4]=1 }
    /^first start_builders.sh stop$/ { starting=0 }
    END { exit !(started["01"] && started["02"]) }
' "$work/data/hooks"
for event in start stop; do
    grep -q "^first builder $event 01$" "$work/data/hooks"
    grep -q "^test-default first jail $event$" "$work/data/hooks"
done
grep -q '^test-default first jail mount$' "$work/data/hooks"
logs=$work/data/logs/bulk/test-default
repo=$work/data/packages/test-default
[ "$(cat "$logs/first/.poudriere.stats_built")" = 3 ]
[ -f "$repo/.latest/All/app-1.pkg" ]
test "$(readlink "$logs/first/index.html")" = build.html
grep -q 'href="logs/app-1.log"' "$logs/first/index.html"
[ ! -e "$repo/All/stray-1.pkg" ]
[ "$(cat "$repo/All/libsmall-1.pkg")" = libsmall-1 ]
run_builder bulk -aNjtest -B incremental
[ "$(cat "$logs/incremental/.poudriere.stats_built")" = 0 ]
run_builder -s IMMUTABLE_BASE=schg -s USE_TMPFS=all -s HTML_TYPE=hosted -s URL_BASE=https://example.org/ports testport -NNjtest -B qa -o misc/app
grep -q 'href="https://example.org/ports/data/test-default/qa/logs/app-1.log"' "$logs/qa/build.html"
if grep -q 'qa done' "$work/data/hooks"; then exit 1; fi
grep -q stage-qa "$logs/qa/logs/app-1.log"
[ "$(readlink "$repo/.latest")" = .real_incremental ]
rc=0
run_builder -s SAVE_WRKDIR=yes -s LOGS_FOR_IGNORED=yes bulk -NNjtest -B failing misc/blocked misc/ignored || rc=$?
[ "$rc" = 2 ]
grep -q 'misc/blocked blocked-1 fail-1' "$logs/failing/.poudriere.ports.skipped"
grep -q 'failing done 0 1 1 1 0' "$work/data/hooks"
[ -f "$logs/failing/logs/errors/fail-1.log" ]
[ "$(readlink "$logs/first/logs/built/app-1.log")" = ../app-1.log ]
grep -q 'Ignoring: unsupported' "$logs/failing/logs/ignored/ignored-1.log"
archive=$work/data/wrkdirs/test-default/default/fail-1.txz
[ "$(tar -xOf "$archive" work/output)" = "failure output" ]
if tar -tf "$archive" | grep -q extra; then exit 1; fi
[ -s "$logs/failing/.data.json" ]
touch "$work/ports/misc/private/.keep"
cat >>"$work/ports/misc/private/Makefile" <<'PORT'
	@df /wrkdirs | grep '^/dev/md'
	@mkdir -p ${WRKDIR}
	@echo "saved" >${WRKDIR}/output
	@test "${FORCE_PACKAGE:U}" = "" && test "${PACKAGE_BUILDING:U}" = ""
# Exercise the full make phase sequence. jexec, env and make share a
# process ID, so make must lead a new session for configure and build.
PREFIX=/usr/local
NEED_ROOT=yes
check-sanity pkg-depends fetch-depends fetch checksum extract-depends extract patch-depends patch build-depends lib-depends run-depends:
	@:
configure build:
	@test $$(ps -p ${.MAKE.PID} -o sid=) -eq ${.MAKE.PID}
	@echo "session leader for ${.TARGET}"
PORT
md_before=$(mdconfig -l)
run_builder -s MFSSIZE=64m -s NO_FORCE_PACKAGE=yes -s NO_PACKAGE_BUILDING=yes -s WRKDIR_ARCHIVE_FORMAT=tzst bulk -wRNjtest -B restricted misc/private
grep -q '^/dev/md' "$logs/restricted/logs/private-1.log"
test "$(mdconfig -l)" = "$md_before"
[ "$(tar -xOf "$work/data/wrkdirs/test-default/default/private-1.tzst" work/output)" = saved ]
[ "$(cat "$logs/restricted/.poudriere.stats_built")" = 1 ]
grep -q 'session leader for configure' "$logs/restricted/logs/private-1.log"
grep -q 'session leader for build' "$logs/restricted/logs/private-1.log"
[ ! -e "$repo/All/private-1.pkg" ]
[ -s "$repo/All/app-1.pkg" ]
echo misc/private >"$reg/test-default-blacklist"
run_builder bulk -Njtest -B blocked misc/private
[ "$(cat "$logs/blocked/.poudriere.stats_ignored")" = 1 ]
# A nonfatal QA violation counts as a failure but leaves an installable
# archive, so consumer must run and both archives must be published.
rc=0
run_builder bulk -Ntkjtest -B kept misc/badqa misc/consumer || rc=$?
[ "$rc" = 1 ]
grep -q '^misc/badqa badqa-1 check-plist ' "$logs/kept/.poudriere.ports.failed"
grep -q '^misc/consumer consumer-1 ' "$logs/kept/.poudriere.ports.built"
test -s "$repo/All/badqa-1.pkg"
test -s "$repo/All/consumer-1.pkg"
# Exercise crash recovery with a real clone and a live rollback snapshot.
# The extra dependent ensures that the worker needs a second clean root.
mkdir "$work/ports/misc/after-slow"
cat >"$work/ports/misc/after-slow/Makefile" <<'PORT'
PORTNAME=after-slow
PKGNAME=after-slow-1
BUILD_DEPENDS=slow:misc/slow
package:
	@false
PORT
if [ "$#" = 3 ]; then
    mv "$reg/hooks" "$work/saved-hooks"
    mkdir "$reg/hooks"
    echo HOOK_PROFILE=inherited >>"$reg/test-default-make.conf"
fi
start_slow() {
    "$bin" -e "$etc" -s MFSSIZE=64m bulk -NNjtest -J1 -B "$1" misc/after-slow 2>"$work/info" &
    pid=$!
    i=0
    # Freezing the reference jail for the mount hook can take longer
    # than ten seconds, especially on a busy ZFS pool.
    until grep -qs 'Building misc/slow' "$logs/$1/logs/slow-1.log"; do
        kill -0 "$pid" 2>/dev/null || { wait "$pid" || :; exit 1; }
        i=$((i+1))
        if [ "$i" -ge 1800 ]; then
            echo "Timed out waiting for the slow worker to start" >&2
            kill -TERM "$pid" 2>/dev/null || :
            wait "$pid" || :
            exit 1
        fi
        sleep .1
    done
}
start_slow interrupted
trap 'kill -TERM "$pid" 2>/dev/null || :; wait "$pid" || :' EXIT
kill -INFO "$pid"
i=0
until grep -q 'misc/slow.*slow-1' "$work/info"; do
    i=$((i+1))
    [ "$i" -lt 100 ] || { cat "$work/info" >&2; exit 1; }
    sleep .1
done
grep -q 'Queued: 2' "$work/info"
run_builder status -bH 2>&1 | grep -q 'misc/slow.*slow-1'
if [ -n "${POUDRIERE_REFERENCE-}" ]; then
    # The shell's own lock helper must lose the race to a live Go build.
    "$POUDRIERE_REFERENCE" -e "$etc" -s NO_ZFS=yes api 'if slock_acquire jail_start_test-default 1; then slock_release jail_start_test-default; exit 1; fi'
fi
trap - EXIT
if [ "$#" = 3 ]; then
    zfs list -H -t snapshot -o name | grep -q "^$3-pdgo-.*@prepkg$"
    # Kill only this script's direct child, while its worker jail is busy.
    kill -KILL "$pid"
    wait "$pid" || :
    if run_builder status -H | grep -q interrupted; then exit 1; fi
    run_builder bulk -njtest misc/lib@small
    if zfs list -H -t snapshot -o name | grep -q "^$3-pdgo-.*@prepkg$"; then exit 1; fi
    grep -q '^stopped:crashed:' "$logs/interrupted/.poudriere.status"
    # An operator can also reap the leases immediately using jail -k,
    # without starting a new build.
    start_slow abandoned
    kill -KILL "$pid"
    wait "$pid" || :
    run_builder jail -k -j test
    if run_builder api 'mastername_runs test-default'; then exit 1; fi
    test -z "$(ls -A "$work/data/.go-builders")"
    echo "jail -k after SIGKILL passed"
else
    run_builder api 'jail_runs test && mastername_runs test-default'
    run_builder status -H | grep -q interrupted
    for arg in -u -dy; do
        rc=0
        run_builder jail "$arg" -j test >"$work/active" 2>&1 || rc=$?
        test "$rc" = 1
        grep -q 'jail test: it is running' "$work/active"
    done
    rc=0
    run_builder bulk -njtest -B conflict misc/app >"$work/active" 2>&1 || rc=$?
    test "$rc" = 1
    grep -q 'jail already running: test-default' "$work/active"
    test ! -e "$logs/conflict"
    run_builder jail -k -j test
    if wait "$pid"; then exit 1; fi
    if run_builder api 'mastername_runs test-default'; then exit 1; fi
    echo "Active build detection, exclusion and jail -k passed"
fi
# Use the real dataset clone on ZFS (no reference archive from jail.sh).
# Record the jid from both packages as well as the hook boundaries.
if [ "$#" = 2 ]; then
    mv "$reg/hooks" "$work/saved-hooks"
    mkdir "$reg/hooks"
fi
cat >"$reg/hooks/builder.sh" <<'HOOK'
set -eu
hash=$(sha256 -qs "$MASTERNAME" | cut -c1-6)
test "$3" = "$POUDRIERE_DATA/.m/$hash/$2"
test "$MASTERMNT" = "$POUDRIERE_DATA/.m/$hash/ref"
test "$(realpath "$MASTERMNT")" = "$(jls -j "$MASTERNAME" path)"
job="$MASTERNAME-job-$2"
echo "$1 $(jls -j "$job" jid)" >>"$POUDRIERE_DATA/reuse"
HOOK
cat >"$reg/hooks/pkgbuild.sh" <<'HOOK'
set -eu
echo "$3 $(jls -j "$MASTERNAME-job-$MY_BUILDER_ID" jid)" >>"$POUDRIERE_DATA/reuse"
HOOK
for port in producer follower; do
    mkdir "$work/ports/misc/$port"
    {
        echo "PORTNAME=$port"
        if [ "$port" = follower ]; then echo 'BUILD_DEPENDS=producer:misc/producer'; fi
        cat <<'PORT'
PKGNAME=${PORTNAME}-1
package:
.if ${PORTNAME} == producer
	@mkdir -p /usr/local
	@touch /etc/dirty /wrkdirs/dirty /usr/local/dirty /packages/dirty
	@ln -s /usr/ports /etc/link
.else
	@test ! -e /etc/dirty && test ! -e /wrkdirs/dirty && test ! -e /usr/local/dirty
	@test ! -L /etc/link && test ! -e /packages/dirty
	@test -f /packages/All/producer-1.pkg
.endif
	@mkdir -p ${PACKAGES}/All
	@echo ${PKGNAME} >${PACKAGES}/All/${PKGNAME}.pkg
PORT
    } >"$work/ports/misc/$port/Makefile"
done
run_builder -s FORCE_MOUNT_HASH=yes -s USE_TMPFS="wrkdir localbase" bulk -NNjtest -J1 -B reuse misc/follower
jid=$(awk '/^start / {print $2}' "$work/data/reuse")
test -n "$jid"
test "$(cat "$work/data/reuse")" = "start $jid
producer-1 $jid
follower-1 $jid
stop $jid"
test -e "$work/ports/misc/producer/Makefile"
if [ -x /usr/local/bin/ccache ] && [ -x /usr/local/bin/ccache-update-links ] &&
    ! readelf -l /usr/local/bin/ccache | grep -q INTERP; then
    mv "$reg/hooks" "$work/reuse-hooks"
    mkdir -p "$work/ccache" "$work/ports/misc/cachecheck"
    cat >"$work/ports/misc/cachecheck/Makefile" <<'PORT'
PKGNAME=cachecheck-1
package:
	@test "${CCACHE_DIR}" = /.ccache
	@test -x /ccache/bin/ccache
	@echo 'int value(void) { return 7; }' >/tmp/cache.c
	@env CCACHE_DIR=/.ccache /ccache/bin/ccache cc -c /tmp/cache.c -o /tmp/cache.o
	@mkdir -p ${PACKAGES}/All
	@cp /tmp/cache.o ${PACKAGES}/All/${PKGNAME}.pkg
PORT
    for mode in no nullfs; do
        run_builder -s "CCACHE_DIR=$work/ccache" -s CCACHE_STATIC_PREFIX=/usr/local \
            -s BUILD_AS_NON_ROOT=no -s USE_TMPFS=data -s "IMMUTABLE_BASE=$mode" \
            bulk -NNjtest -J1 -B "cache-$mode" misc/cachecheck
    done
    env CCACHE_DIR="$work/ccache" /usr/local/bin/ccache -s >"$work/ccache-stats"
    grep -Eq '^cache hit .*[1-9]' "$work/ccache-stats"
    echo "Static ccache reuse passed"
fi
test "$(mdconfig -l)" = "$md_before"
[ ! -e "$base/etc/reference-marker" ]
[ -z "$(ls -A "$work/data/.go-builders")" ]
[ -z "$(find "$work/data/.m" -type l -print)" ]
if mount -p | grep -Fq "$work/"; then exit 1; fi
rm -rf "$work"
echo "Native integration passed"
