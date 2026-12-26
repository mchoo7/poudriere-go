#!/bin/sh
# Run on a disposable FreeBSD system with a separate reference binary.
set -eu
[ "$(uname -s)" = FreeBSD ] || exit 69
[ "$#" = 2 ] || { echo "usage: $0 reference-binary candidate-binary" >&2; exit 64; }
old=$(realpath "$1")
new=$(realpath "$2")
[ "$old" != "$new" ] && [ -x "$old" ] && [ -x "$new" ] || exit 64
unset POUDRIERE_NATIVE_BUILDERS POUDRIERE_ENV_INHERIT
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
etc=$work/etc
mkdir -p "$etc/poudriere.d" "$work/root/data/logs/bulk" "$work/distfiles"
cat >"$etc/poudriere.conf" <<EOF
NO_ZFS=yes
BASEFS=$work/root
DISTFILES_CACHE=$work/distfiles
USE_TMPFS=no
QUEUE_SOCKET=$work/sock
WATCHDIR=$work/watch
PIDFILE=$work/daemon.pid
EOF
old_scripts=${old%/bin/*}/share/poudriere
new_scripts=/usr/local/share/poudriere
checks=0
as_user=false
invoke() {
    if "$as_user"; then
        # The positional parameters pass unchanged through su.
        su -m nobody -c 'exec "$@"' sh "$@"
    else
        "$@"
    fi
}
compare() {
    rc1=0
    rc2=0
    invoke "$old" "$@" >"$work/ref.out" 2>"$work/ref.err" || rc1=$?
    invoke "$new" "$@" >"$work/new.out" 2>"$work/new.err" || rc2=$?
    # The Go implementation adds one command to the top-level usage.
    if grep -q '^Usage: poudriere \[-ANv\]' "$work/ref.out" && ! grep -q '^    web ' "$work/ref.out"; then
        echo '    web          -- Serve the web console or export a build report' >>"$work/ref.out"
    fi
    # The Go CLI reports the command instead of a shell stack. Compare
    # error counts and dry-run markers. Check the actual wording in Go.
    for side in ref new; do
        if [ "$side" = ref ]; then scripts=$old_scripts; else scripts=$new_scripts; fi
        awk -v path="$scripts/" -v side="$side" -v command="${3-}" '
            { sub(/\[[0-9][0-9]:[0-5][0-9]:[0-5][0-9]\] /, "[HH:MM:SS] ") }
            { sub(/\[[0-9]+\] Dev: Jobs:/, "[PID] Dev: Jobs:") }
            side == "ref" && /api\.sh: [Ii]llegal option/ { next }
            side == "ref" && /^Illegal option -/ && command == "api" { next }
            side == "new" && /Error:/ && index($0, path) { exit 1 }
            /Error:/ || /^(Illegal option -|No arg for -|Missing: (JAILNAME|VERSION))/ {
                print (index($0, "[Dry Run]") ? "[Dry Run] Error" : "Error")
                next
            }
            { if (i=index($0,path)) $0=substr($0,1,i-1) "share/poudriere/" substr($0,i+length(path)); print }
        ' "$work/$side.err" >"$work/$side.normal"
    done
    # Both stdout and stderr may carry elapsed times from msg helpers.
    for side in ref new; do
        sed -E -e "/^Unknown flag '[?]'$/d" -e 's/^\[[0-9]{2}:[0-5][0-9]:[0-5][0-9]\] /[HH:MM:SS] /' "$work/$side.out" >"$work/$side.stdout"
    done
    if [ "$rc1" != "$rc2" ] || ! cmp -s "$work/ref.stdout" "$work/new.stdout" ||
        ! cmp -s "$work/ref.normal" "$work/new.normal"; then
        echo "Mismatch for $* (status $rc1 vs $rc2)" >&2
        diff -u "$work/ref.out" "$work/new.out" || :
        diff -u "$work/ref.err" "$work/new.err" || :
        exit 1
    fi
    checks=$((checks+1))
}
compare
compare help
compare version
compare -- version
compare -NAv version
compare -vvv -N -sX=test version
compare -e "$etc" -sbad-name=x status
compare -e "$work/no-such-directory" version
compare -s
compare -Z
compare nonexistent
for cmd in audit bulk distclean foreachport image jail jails logclean options pkgclean ports repo status testport; do
    compare -e "$etc" "$cmd" -h
    compare -e "$etc" "$cmd" -Q
    compare -e "$etc" "$cmd"
done
compare -e "$etc" queue
compare -e "$etc" daemon -p "$work/daemon.pid" -k
# The api command must expand these variables in its own environment.
# shellcheck disable=SC2016
compare -e "$etc" -s 'KEY=one two' -s KEY=three api 'echo "$KEY" "$POUDRIERE_PKGNAME"'
CUSTOM='a b'
export CUSTOM
# shellcheck disable=SC2016
compare -Ne"$etc" -sCUSTOM api 'echo "$CUSTOM" "$USE_COLORS"'
compare -e "$etc" jail -l
compare -e "$etc" jails -lnq
compare -e "$etc" ports -l
compare -e "$etc" ports -qln
compare -e "$etc" status
compare -e "$etc" status -afH
compare -e "$etc" status -B latest-done -cH
compare -e "$etc" -vv status -afH
compare -e "$etc" -vvv -s TEST_VALUE=first -s TEST_VALUE=second status -afH
compare -e "$etc" -vvvv status -afH
compare -e "$etc" -d status -afH
compare -e "$etc" -vvv api true
compare -e "$etc" -d api true
compare -e "$etc" api 'exit 7'
compare -e "$etc" api 'exit 64'
compare -e "$etc" api 'exit 130'
compare -e "$etc" -s ERROR_VERBOSE=0 api 'exit 2'
# shellcheck disable=SC2016
compare -e "$etc" api 'echo "$SHFLAGS"'
compare -e "$etc" bulk -j no-such-jail -n -J2:3 ports-mgmt/pkg
compare -e "$etc" testport -j missing -o misc/foo@tiny
compare -e "$etc" repo -j missing
compare -e "$etc" audit -j missing
# Exercise the published protocol and nonempty registry rows without
# creating a system jail or changing an installed ports tree.
master="$work/root/data/logs/bulk/j-default"
log="$master/smoke"
mkdir -p "$log" "$etc/poudriere.d/jails/j" "$etc/poudriere.d/ports/default"
for kind in jails/j ports/default; do
    dir="$etc/poudriere.d/$kind"
    echo null >"$dir/method"
    echo 1700000000 >"$dir/timestamp"
    echo "$work/root" >"$dir/mnt"
done
echo amd64 >"$etc/poudriere.d/jails/j/arch"
echo 15.1-RELEASE >"$etc/poudriere.d/jails/j/version"
ln -s smoke "$master/latest"
ln -s smoke "$master/latest-done"
for pair in mastername=j-default buildname=smoke ptname=default jailname=j \
    status=stopped:done: stats_queued=1 stats_built=1 stats_inspected=0 \
    stats_ignored=0 stats_failed=0 stats_skipped=0 stats_fetched=0; do
    echo "${pair#*=}" >"$log/.poudriere.${pair%%=*}"
done
echo 'misc/example example-1 0' >"$log/.poudriere.ports.built"
compare -e "$etc" jail -l
compare -e "$etc" jail -i -j j
# The CLI measures elapsed time using the status journal. The public
# started/ended values can differ by several seconds during startup.
echo 1700000000 >"$log/.poudriere.started"
echo 1700000999 >"$log/.poudriere.ended"
echo '1700000001:stopped:done:' >"$log/.poudriere.status.journal%"
compare -e "$etc" jail -i -j j -p default
compare -e "$etc" -s FORCE_MOUNT_HASH=yes jail -i -j j -p default
compare -e "$etc" -s FORCE_MOUNT_HASH=yes pkgclean -anj j
compare -e "$etc" status -aH
echo 'parallel_build:' >"$log/.poudriere.status"
compare -e "$etc" status -H
echo 'stopped:done:' >"$log/.poudriere.status"
if [ "$(id -u)" = 0 ]; then
    chmod 711 "$work"
    as_user=true
    compare -e "$etc" bulk -nj j misc/foo
    compare -e "$etc" testport -j j -o misc/foo
    compare -e "$etc" repo -j j
    compare -e "$etc" pkgclean -anj j
    compare -e "$etc" jail -u -j missing
    compare -e "$etc" jail -u -j j
    compare -e "$etc" ports -u -p missing
    compare -e "$etc" ports -u -p default
    as_user=false
    chmod 700 "$work"
fi
compare -e "$etc" api jget j arch
compare -e "$etc" api pget default method
# All expressions below must be evaluated by the selected executable.
# shellcheck disable=SC2016
{
    compare -e "$etc" api 'jail_exists j && porttree_exists default && jget j version && pget default mnt'
    compare -e "$etc" api 'jail_exists missing || echo no-jail; porttree_exists missing || echo no-tree'
    compare -e "$etc" api '_jget path j mnt; _pget kind default method; echo "$path $kind"'
    compare -e "$etc" api 'v=old; _jget v missing method || echo "missing=$? x=$v"; pget default missing || echo "missing=$?"'
    compare -e "$etc" api 'jset j test "two words"; jget j test; pset default test hello; pget default test'
    compare -e "$etc" api 'echo "$POUDRIERE_DATA $WATCHDIR $QUEUE_SOCKET $PIDFILE";get_data_dir'
    compare -e "$etc" api 'echo "$USE_TMPFS $HTML_TYPE $CHECK_CHANGED_DEPS $CHECK_CHANGED_OPTIONS $BUILD_AS_NON_ROOT $PKG_REPRODUCIBLE"'
    compare -e "$etc" api 'echo "$PKG_NO_VERSION_FOR_DEPS $SKIP_RECURSIVE_REBUILD $TRIM_ORPHANED_BUILD_DEPS $DELETE_UNKNOWN_FILES"'
    compare -e "$etc" -s BUILDNAME=latest -s MASTERNAME=j-default -s POUDRIERE_BUILD_TYPE=bulk api '_log_path result; echo "$result"; bget stats_built; bget ports.built'
    compare -e "$etc" api 'MASTERNAME=j-default; BUILDNAME=smoke; POUDRIERE_BUILD_TYPE=bulk; _bget v status; echo "$v"; _bget v missing || echo "$?"'
    compare -e "$etc" api 'printf "%s\n" "$#"' 'arg'
    compare -e "$etc" api 'echo "$NOLINUX|$USE_PROCFS|$USE_FDESCFS|$HTML_JSON_UPDATE_INTERVAL|$NO_PACKAGE_BUILDING|$NO_FORCE_PACKAGE|$SAVE_WRKDIR|$WRKDIR_ARCHIVE_FORMAT|$LOGS_FOR_IGNORED|$DURATION_FORMAT|$USE_COLORS|$USE_TMPFS|$MAX_EXECUTION_TIME|$NOHANG_TIME|$ALLOW_MAKE_JOBS|$COMMIT_PACKAGES_ON_FAILURE|$DISTFILES_CACHE"'
    compare -e "$etc" api 'echo "$MAX_EXECUTION_TIME_EXTRACT|$MAX_EXECUTION_TIME_INSTALL|$MAX_EXECUTION_TIME_PACKAGE|$MAX_EXECUTION_TIME_DEINSTALL|$QEMU_MAX_EXECUTION_TIME|$QEMU_NOHANG_TIME"'
}
compare -e "$etc" distclean -n
compare -e "$etc" distclean -an -p missing
compare -e "$etc" distclean -af x misc/foo
compare -e "$etc" distclean -nf "$work/404"
compare -e "$etc" distclean -nf "$work/404" misc/foo
compare -e "$etc" -s WRKDIR_ARCHIVE_FORMAT=bad status -afHc
compare -e "$etc" -s WRKDIR_ARCHIVE_FORMAT=bad bulk -j missing misc/foo
compare -e "$etc" jail -i -j missing
compare -e "$etc" jail -u -j missing
compare -e "$etc" jail -r new -j missing
compare -e "$etc" jail -c -j j -v 15.1-RELEASE
compare -e "$etc" jail -c -j j
compare -e "$etc" jail -c -j missing -m null
compare -e "$etc" ports -d -p missing
compare -e "$etc" ports -u -p missing
compare -e "$etc" ports -c -p default
compare -e "$etc" queue invalid
compare -e "$etc" pkgclean -n -j missing
compare -e "$etc" pkgclean -n -j j
compare -e "$etc" pkgclean -n -j j -p missing -a
compare -e "$etc" foreachport -j missing -a /bin/sh
compare -e "$etc" bulk -n -j missing
compare -e "$etc" bulk -n -j j
compare -e "$etc" bulk -j j -n -a misc/foo
compare -e "$etc" bulk -j j -f "$work/nofile"
compare -e "$etc" bulk -j j -p missing misc/foo
compare -e "$etc" testport -j j
compare -e "$etc" -s ATOMIC_PACKAGE_REPOSITORY=no bulk -n -j j misc/foo
compare -e "$etc" -s ATOMIC_PACKAGE_REPOSITORY=no testport -n -j j misc/foo
compare -e "$etc" testport -n -j missing
compare -e "$etc" testport -j j -p missing -o misc/foo
compare -e "$etc" repo -j j -p missing
compare -e "$etc" repo -j j
compare -e "$etc" pkgclean -naj j
compare -e "$etc" image -j missing -t tar
compare -e "$etc" image -j j
compare -e "$etc" image -j j -t bad
compare -e "$etc" image -j j -t tar -f "$work/nofile"
for flag in c f m P X; do
    compare -e "$etc" image -j j -t tar "-$flag" "pd-missing-$$"
done
compare -e "$etc" jails -qln
compare -e "$etc" ports -lq
compare -e "$etc" status -afHc
compare -e "$etc" status -B latest-done -H
compare -e "$etc" status -a -j j -p default -z 0
compare -e "$etc" status -b -B smoke
compare -e "$etc" status -r -B smoke
compare -e "$etc" -s URL_BASE=https://example.invalid status -afH
compare -e "$etc" audit -j j
for jail in older newest; do
    cp -R "$etc/poudriere.d/jails/j" "$etc/poudriere.d/jails/$jail"
done
echo 9.3-RELEASE >"$etc/poudriere.d/jails/older/version"
echo 15.10-RELEASE >"$etc/poudriere.d/jails/newest/version"
compare -e "$etc" jail -l
compare -e "$etc" jail -ql
compare -e "$etc" jail -nql
# Missing option arguments, unknown flags and commands that require selectors.
for cmd in audit bulk distclean foreachport image jail logclean options pkgclean ports repo status testport; do
    for flag in -j -p -z -B -f -J -o; do
        # Only missing required arguments and unknown options.
        case $cmd:$flag in
            jail:-B|image:-B|ports:-B|repo:-B|image:-j|image:-J) continue ;;
        esac
        compare -e "$etc" "$cmd" "$flag"
    done
done
mkdir -p "$work/root/data/logs/bulk/latest-per-pkg" "$master/latest-per-pkg"
compare -e "$etc" jail -i
compare -e "$etc" jail -k
compare -e "$etc" jail -k -j pd-absent
compare -e "$etc" -s PARALLEL_JOBS=3 jail -k -j j -p default -z absent
compare -e "$etc" jail -s
compare -e "$etc" jail -u
compare -e "$etc" jail -j missing -i
compare -e "$etc" ports -j missing
compare -e "$etc" ports -p missing -l
compare -e "$etc" testport -j missing
compare -e "$etc" bulk -n
compare -e "$etc" bulk -n -a
compare -e "$etc" bulk -j missing
compare -e "$etc" bulk -J 0 -j missing -n misc/foo
compare -e "$etc" bulk -j missing -n -J 1:2 misc/foo
compare -e "$etc" testport -n
compare -e "$etc" testport -n -o misc/foo
compare -e "$etc" foreachport -n
compare -e "$etc" foreachport -j missing
compare -e "$etc" pkgclean -n
compare -e "$etc" distclean -p default -n
compare -e "$etc" options -j missing
compare -e "$etc" options -j missing misc/foo
compare -e "$etc" audit -p default
compare -e "$etc" repo -p default
compare -e "$etc" image -t tar
compare -e "$etc" status -rb
compare -e "$etc" status -r -aH
compare -e "$etc" status -j bad -afH
compare -e "$etc" status -a -f -p bad -H
compare -e "$etc" status -j j -aH -z 0
compare -e "$etc" status -- bad
compare -e "$etc" logclean -n
compare -e "$etc" logclean -n -a
compare -e "$etc" logclean -n -j j
compare -e "$etc" logclean -n -B smoke
compare -e "$etc" logclean -n -N0 -a
compare -e "$etc" logclean -n -N1
compare -e "$etc" logclean -n -a -B no-match
compare -e "$etc" options -p missing -s misc/foo
compare -e "$etc" options -s
compare -e "$etc" jail -d
compare -e "$etc" jail -c
mkdir -p "$work/src"
compare -e "$etc" jail -c -j current -a amd64 -m null -S "$work/src"
compare -e "$etc" pkgclean -n -j j -r misc/foo
compare -e "$etc" pkgclean -n -j j -C -f "$work/no-such-list"
# Exercise refusal on an actual tty and EOF on a non-interactive fd.
if [ "$(id -u)" -eq 0 ]; then
    for cli in "$old" "$new"; do
        "$cli" -e "$etc" ports -c -p ttycheck -m null -M "$work/src" >/dev/null
        rc=0
        printf 'n\n' | script -eq /dev/null "$cli" -e "$etc" ports -d -p ttycheck >/dev/null || rc=$?
        test "$rc" = 1
        test -d "$etc/poudriere.d/ports/ttycheck"
        "$cli" -e "$etc" ports -d -p ttycheck </dev/null >/dev/null
        test ! -e "$etc/poudriere.d/ports/ttycheck"
    done
    # A crash between two completed runs must not become latest-done.
    for cli in "$old" "$new"; do
        history=$(mktemp -d "$work/history.XXXXXX")
        bulk="$history/root/data/logs/bulk"
        mkdir -p "$history/poudriere.d" "$bulk/latest-per-pkg"
        printf 'NO_ZFS=yes\nBASEFS=%s/root\n' "$history" >"$history/poudriere.conf"
        m="$bulk/history-default"
        for b in 1 2 3; do
            mkdir -p "$m/$b/logs"
            echo history >"$m/$b/.poudriere.jailname"
            echo default >"$m/$b/.poudriere.ptname"
            echo "170000000$b" >"$m/$b/.poudriere.started"
            echo "170000001$b" >"$m/$b/.poudriere.ended"
            echo stopped:done: >"$m/$b/.poudriere.status"
            echo log >"$m/$b/logs/demo-1.log"
        done
        echo stopped:crashed: >"$m/2/.poudriere.status"
        mkdir -p "$m/latest-per-pkg"
        ln "$m/3/logs/demo-1.log" "$m/latest-per-pkg/demo-1.log"
        ln -s 3 "$m/latest"
        ln -s 3 "$m/latest-done"
        "$cli" -e "$history" logclean -y -j history -B 3 -N 0 >/dev/null
        test ! -e "$m/3"
        test "$(readlink "$m/latest")" = 2
        test "$(readlink "$m/latest-done")" = 1
    done
    checks=$((checks+1))
fi
# Compare config diagnostics and shell helpers through the same user-facing interface.
mkdir -p "$work/empty/poudriere.d"
compare -e "$work/empty" status -afH
echo 'NO_ZFS=yes' > "$work/empty/poudriere.conf"
compare -e "$work/empty" status -afH
echo "BASEFS=$work/missing" >> "$work/empty/poudriere.conf"
compare -e "$work/empty" status -afH
compare -e "$etc" -s BUILD_AS_NON_ROOT=yes -s CCACHE_DIR=/tmp/ccache status -afH
compare -e "$etc" -s USE_TMPFS=invalid status -afH
compare -e "$etc" -s USE_TMPFS=yes -s MFSSIZE=1g status -afH
# The main file overrides -s USE_TMPFS. Exercise the actual error
# paths as well, with that assignment removed.
sed '/^USE_TMPFS=/d' "$etc/poudriere.conf" >"$work/empty/poudriere.conf"
compare -e "$work/empty" -s USE_TMPFS=invalid status -afH
compare -e "$work/empty" -s USE_TMPFS=yes -s MFSSIZE=1g status -afH
compare -e "$etc" -s IMMUTABLE_BASE=invalid status -afH
compare -e "$etc" -s MUTABLE_BASE=no status -afH
compare -e "$etc" -s MUTABLE_BASE=invalid status -afH
# Derive the settings inventory from the installed reference. Preserve
# the distinction between an empty value and a variable left unset.
sample=${old%/bin/*}/etc/poudriere.conf.sample
names=$(sed -nE 's/^[#[:space:]]*([A-Z][A-Z_0-9]+)=.*/\1/p' "$sample" | sort -u)
test -n "$names"
snapshot=
for name in $names TMPFS_DATA TMPFS_WRKDIR TMPFS_ALL TMPFS_LOCALBASE TMPFS_IMAGE; do
    snapshot="$snapshot printf '%s\n' \"$name=\${$name-<unset>}\";"
done
compare -e "$work/empty" api "$snapshot"
for pair in 'no no' 'yes schg' 'data nullfs' 'all yes' 'image no'; do
    compare -e "$work/empty" -s "USE_TMPFS=${pair% *}" -s "IMMUTABLE_BASE=${pair#* }" api "$snapshot"
done
compare -e "$work/empty" -s 'USE_TMPFS=wrkdir data image localbase' -s IMMUTABLE_BASE=nullfs api "$snapshot"
compare -e "$work/empty" -s 'USE_TMPFS=wrkdir all data localbase' api "$snapshot"
compare -e "$etc" -s USE_TMPFS=all -s ALLOW_MAKE_JOBS=yes -s CCACHE_DIR=/tmp/ccache api "$snapshot"
# shellcheck disable=SC2016
{
    compare -e "$etc" api 'x="two words"; getvar x v; echo "$v";isset x;getvar x;unset x;getvar x v || echo "$?:${v-missing}";isset x || echo absent'
    compare -e "$etc" api 'msg foo;msg_n abc;echo;msg_warn warn;msg_error error;msg_verbose hidden;msg_debug hidden'
    compare -e "$etc" -vv -A api 'msg_verbose ok;msg_debug hi;msg_error ouch;msg_warn warning'
    compare -e "$etc" api 'err 7 "bad value"'
}
# Internal trace commands differ. Check the caller-visible flags and
# whether each interpreter traces the exit handler.
for flag in -x -X; do
    for exe in "$old" "$new"; do
        # shellcheck disable=SC2016
        "$exe" -e "$etc" "$flag" api 'echo "$SHFLAGS:${SETX_EXIT:-0}"' >"$work/flags" 2>"$work/trace"
        grep -q 'eval ' "$work/trace"
        case "$flag" in
        -x) grep -q 'x.*:0$' "$work/flags"; if grep -Eq '\+ exit 0$' "$work/trace"; then exit 1; fi ;;
        -X) grep -q 'x.*:1$' "$work/flags"; grep -Eq '\+ exit 0$' "$work/trace" ;;
        esac
    done
    checks=$((checks+1))
    # Caller code can turn tracing off. -X must still trace the exit
    # handler, while usage and interruption exits suppress error reports.
    for code in 0 1 64 70 130; do
        for exe in "$old" "$new"; do
            status=0
            "$exe" -e "$etc" "$flag" api "set +x; exit $code" >"$work/out" 2>"$work/trace" || status=$?
            test "$status" = "$code"
            traced=-x
            if grep -Eq "\+ exit $code$" "$work/trace"; then traced=-X; fi
            test "$traced" = "$flag"
            case "$code" in
            1|70)
                grep -q '^\[ERROR\] Unhandled error!' "$work/trace"
                grep -q "^Exiting with status $code$" "$work/trace"
                ;;
            *)
                if grep -Eq '^(\[ERROR\]|Exiting with status)' "$work/trace"; then exit 1; fi
                ;;
            esac
        done
        checks=$((checks+1))
    done
done
# shellcheck disable=SC2016
{
    compare -e "$etc" -A api 'echo "$COLOR_WARN $COLOR_ERROR $COLOR_PORT $COLOR_PHASE $COLOR_DRY_MODE $COLOR_RESET"'
    compare -e "$etc" -A bulk -njmissing misc/foo
    compare -e "$etc" -AN bulk -njmissing misc/foo
    compare -e "$etc" -A -s COLOR_ERROR=override bulk -jmissing misc/foo
    compare -e "$etc" -A -s FORCE_MOUNT_HASH=yes pkgclean -anj j
    compare -e "$etc" -A queue nonexistent
    compare -e "$etc" -A jail -u -jmissing
    compare -e "$etc" -A status -abH
    compare -e "$etc" -A api 'echo "$USE_COLORS $FORCE_COLORS"'
    compare -e "$etc" -AN api 'echo "$USE_COLORS $FORCE_COLORS"'
    compare -e "$etc" -s CCACHE_DIR=/tmp/ccache api 'echo "$BUILD_AS_NON_ROOT $CCACHE_DIR_NON_ROOT_SAFE $CCACHE_GROUP $CCACHE_JAIL_PREFIX"'
    compare -e "$etc" -s CCACHE_DIR=/tmp/ccache -s CCACHE_DIR_NON_ROOT_SAFE=yes -s PORTBUILD_USER=worker api 'echo "$BUILD_AS_NON_ROOT $CCACHE_GROUP $PORTBUILD_GROUP $PORTBUILD_USER"'
    compare -e "$etc" -s FREEBSD_GIT_HOST=example.org -s FREEBSD_SVN_HOST=example.org api 'echo "$GIT_BASEURL $GIT_PORTSURL $SVN_HOST"'
    compare -e "$etc" -s GIT_URL=legacy -s FREEBSD_GIT_PORTSURL=unused api 'echo "$GIT_PORTSURL"'
    compare -e "$etc" -s RESOLV_CONF= api 'echo "$RESOLV_CONF|$INTERACTIVE_SHELL"'
    compare -e "$etc" api 'echo "$SCRIPTNAME $EX_USAGE $EX_DATAERR $EX_SOFTWARE $EX_IOERR $ORIGINSPEC_SP_SEP $ORIGINSPEC_FL_SEP"'
    compare -e "$etc" api 'echo "$IPARGS $LOCALIPARGS $DEVFS_RULESET $MAX_FILES $DISALLOW_NETWORKING $RESTRICT_NETWORKING"'
    compare -e "$etc" api 'echo "$KEEP_OLD_PACKAGES_COUNT $ALLOW_MAKE_JOBS_PACKAGES $PACKAGE_FETCH_URL $PACKAGE_FETCH_WHITELIST $NULLFS_PATHS"'
    compare -e "$etc" api 'echo "$NCPU $PARALLEL_JOBS $PRIORITY_BOOST_VALUE $FLAVOR_DEFAULT_ALL $IMMUTABLE_BASE $PKG_HASH"'
    hooks=$etc/poudriere.d/hooks
    mkdir -p "$hooks/plugins/one"
    cat >"$hooks/custom.sh" <<'HOOK'
echo "$PWD $# [$1] [$2] [$3] $MASTERNAME $BUILDNAME $MY_JOBID $MY_BUILDER_ID $VERBOSE $BUILD_URL $LOG_URL $LOG"
HOOK
    echo 'echo "plugin $1 $2 $3"' >"$hooks/plugins/one/custom.sh"
    compare -e "$etc" api 'have_hook missing || echo absent; have_hook custom; MASTERNAME=demo-default; BUILDNAME=r1; MY_BUILDER_ID=03; POUDRIERE_BUILD_TYPE=bulk; URL_BASE=https://example.org; run_hook -v custom start "port name" "x y"'
    compare -e "$etc" api 'BUILDNAME=r1; run_hook_file "$HOOKDIR/custom.sh" custom stop build logs dir "arg one" "two"'
    echo 'exit 3' >"$hooks/custom.sh"
    compare -e "$etc" api 'run_hook custom start'
    compare -e "$etc" api 'have_hook'
    compare -e "$etc" api 'run_hook -v custom'
    compare -e "$etc" api 'run_hook -z custom start'
    compare -e "$etc" api 'run_hook_file'
    compare -e "$etc" api 'err 2'
    rm "$hooks/custom.sh"
    compare -e "$etc" api 'have_hook custom && echo plugin; run_hook custom stop a b'
    compare -e "$etc" api 'originspec_decode misc/app@tiny~docs o f s; originspec_encode spec "$o" "$f" "$s"; echo "$o $f $s $spec"'
    compare -e "$etc" api 'originspec_decode misc/app o f s; originspec_encode spec "$o" "$f" "$s"; echo "$o $f $s $spec"'
    compare -e "$etc" api 'jail_runs pd-comparison-absent || echo "jail=$?"; mastername_runs pd-comparison-absent-default || echo "master=$?"'
    compare -e "$etc" api 'for p in a-1 . .. ../a; do pkgname_is_valid "$p" && echo yes || echo no; done'
    compare -e "$etc" api 'porttree_list'
    compare -e "$etc" api 'get_host_arch a; echo "$a"; MASTERNAME=test:default; _mastermnt MASTERMNT; _my_path p; echo "$p $MASTERMNTROOT $MASTERMNTREL $MASTERMNTREL_ABS"; MY_BUILDER_ID=02; _my_name n; _my_path p; echo "$n $p"'
    compare -e "$etc" -s FORCE_MOUNT_HASH=yes api 'MASTERNAME=j-default; _mastermnt m; echo "$m $mROOT $mREL"'
    compare -e "$etc" api 'MASTERNAME=test; BUILDNAME=a+b+c; build_url u || echo "$?:$u"; log_url l || echo "$?:$l"; URL_BASE=https://example.org; build_url u; log_url l; echo "$u $l"'
}
for profile in s p j p-s j-p j-s j-p-s default missing missing-default; do
    printf 'echo "reading %s"\n' "$profile" >"$etc/poudriere.d/$profile-poudriere.conf"
done
compare -e "$etc" status -j j -p p -z s -afH
compare -e "$etc" ports -l
compare -e "$etc" bulk -j missing misc/foo
compare -e "$etc" bulk -j missing -p default misc/foo
compare -e "$etc" testport -j missing -o misc/foo
compare -e "$etc" audit -j missing
compare -e "$etc" repo -j missing
compare -e "$etc" pkgclean -j missing -n -a
echo "$checks comparisons passed"
