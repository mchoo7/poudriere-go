#!/bin/sh
# On a disposable host compare an unchanged installation across a binary
# swap. Only the reference executable runs the shell build.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" = 4 ] || { echo "usage: $0 reference candidate base.txz pkg-distfile" >&2; exit 64; }
old=$(realpath "$1")
new=$(realpath "$2")
base=$(realpath "$3")
pkg=$(realpath "$4")
ports=$(realpath "$(dirname "$0")/../test-ports")
[ "$old" != "$new" ] && [ -x "$old" ] && [ -x "$new" ] || exit 64
work=$(mktemp -d /var/tmp/pd-migration.XXXXXXXX)
echo "Using $work"
etc=$work/etc
mkdir -p "$etc/poudriere.d" "$work/distfiles" "$work/jail"
tar -xf "$base" -C "$work/jail"
cp "$pkg" "$work/distfiles/freebsd-pkg-2.1.0_GH0.tar.gz"
cat >"$etc/poudriere.conf" <<CONF
BASEFS=$work
DISTFILES_CACHE=$work/distfiles
NO_ZFS=yes
PARALLEL_JOBS=3
USE_TMPFS=yes
CONF
echo ALLOW_UNSUPPORTED_SYSTEM=yes >"$etc/poudriere.d/make.conf"
reference() {
    "$old" -e "$etc" "$@"
}
candidate() {
    "$new" -e "$etc" "$@"
}
reference jail -c -j migration -v 14.5-RELEASE -m null -M "$work/jail"
for t in default subpkg omnibus; do
    reference ports -c -m null -p "$t" -M "$ports/$t"
done
repo=$work/data/packages/migration-default
logs=$work/data/logs/bulk/migration-default
# No registry entry exists for this live jail. Both commands must check
# the kernel before cleaning up the master's data.
(
    orphan="$work/data/packages/pdorphan-default"
    mkdir -p "$orphan/All"
    touch "$orphan/All/guard.pkg"
    jail -c persist name=pdorphan-default path="$work/jail"
    trap 'jail -r pdorphan-default' EXIT
    for cli in reference candidate; do
        rc=0
        "$cli" jail -dy -j pdorphan -C all >"$work/$cli.orphan" 2>&1 || rc=$?
        test "$rc" = 1
        test -e "$orphan/All/guard.pkg"
    done
)
mkdir -p "$work/sources/sys/conf"
printf '%s\n' 'REVISION="14.5"' 'BRANCH="RELEASE"' >"$work/sources/sys/conf/newvers.sh"
for cli in reference candidate; do
    (
        "$cli" jail -c -j pdsource -m null -M "$work/jail" -S "$work/sources"
        test "$(cat "$etc/poudriere.d/jails/pdsource/version")" = 14.5-RELEASE
        "$cli" jail -s -j pdsource
        trap '"$cli" jail -k -j pdsource' EXIT
        jexec pdsource-default test -f /usr/src/sys/conf/newvers.sh
        if jexec pdsource-default touch /usr/src/write-probe; then exit 1; fi
    )
    "$cli" jail -dy -j pdsource
    test -e "$work/jail/etc/login.conf"
done
echo "Active orphan protection and read-only source mounts passed"
# During the startup window there is no jail for jls to find. Hold the
# reference implementation's startup lock and try a simultaneous dry run.
mkdir "$work/locks"
echo "SHARED_LOCK_DIR=$work/locks" >>"$etc/poudriere.conf"
reference api 'slock_acquire jail_start_migration-default 1 &&
    { touch "$SHARED_LOCK_DIR/acquired"; while [ ! -e "$SHARED_LOCK_DIR/release" ]; do sleep .1; done; slock_release jail_start_migration-default; }' &
owner=$!
trap 'touch "$work/locks/release"; wait "$owner" || :' EXIT
until [ -f "$work/locks/acquired" ]; do kill -0 "$owner"; sleep .1; done
rc=0
candidate bulk -nj migration -B locked -O subpkg misc/subpkg-plain >"$work/lock.out" 2>&1 || rc=$?
test "$rc" = 1
grep -q 'jail already running: migration-default' "$work/lock.out"
test ! -e "$logs/locked"
touch "$work/locks/release"
wait "$owner"
trap - EXIT
# Refuse an active shell builder even when its reference jail has exited.
(
    jail -c persist name=migration-default-job-03-n path="$work/jail"
    trap 'jail -r migration-default-job-03-n' EXIT
    for cli in reference candidate; do
        rc=0
        "$cli" bulk -nj migration -O subpkg -B "blocked-$cli" misc/subpkg-plain >"$work/$cli.out" 2>"$work/$cli.err" || rc=$?
        test "$rc" = 1
        test ! -e "$logs/blocked-$cli"
        sed -E 's|^\[[0-9:]+\] ||; s|Error: /[^ ]*/share/poudriere/([^/]+)\.sh:[^:]+:[0-9]+:[ ]*|Error: \1: |' "$work/$cli.err" >"$work/$cli.error"
    done
    grep -q 'jail already running: migration-default' "$work/reference.error"
    cmp "$work/reference.error" "$work/candidate.error"
)
echo "Active shell builder rejection passed"
check_plan() {
    reference bulk -j migration -O "$2" -n -B "old-$1" "$3" >"$work/old" 2>"$work/old.err" || { cat "$work/old.err" >&2; exit 1; }
    candidate bulk -j migration -O "$2" -n -B "new-$1" "$3" >"$work/new" 2>"$work/new.err" || { cat "$work/new.err" >&2; exit 1; }
    for cli in old new; do
        sed -E 's/^\[[0-9:]+\] //' "$work/$cli.err" >"$work/$cli.normal"
    done
    cmp "$work/old.normal" "$work/new.normal"
    for file in "$logs/old-$1"/.poudriere.stats_* "$logs/old-$1"/.poudriere.ports.queued; do
        cmp "$file" "$logs/new-$1/${file##*/}"
    done
    for graph in all_pkgs all_pkgs_not_ignored pkg_deps pkg_deps.dot pkg_pool; do
        for cli in old new; do
            sort "$logs/$cli-$1/.poudriere.$graph%" >"$work/$cli.graph"
        done
        cmp "$work/old.graph" "$work/new.graph"
    done
    # Shell workers append to tobuild as metadata queries finish. Their
    # completion order also determines the order on the console.
    for cli in old new; do
        sort "$logs/$cli-$1/.poudriere.ports.tobuild" >"$work/$cli.plan"
        sed -n -E 's/^.*\[Dry Run\] (Would build |No packages would )(.*)$/\1\2/p' "$work/$cli" >"$work/$cli.summary"
        sed -n 's/^.*Ports to build: //p' "$work/$cli" | tr ' ' '\n' | sort >>"$work/$cli.summary"
    done
    cmp "$work/old.plan" "$work/new.plan"
    test -s "$work/old.summary"
    cmp "$work/old.summary" "$work/new.summary"
}
echo stale >"$work/distfiles/obsolete"
for cli in reference candidate; do
    "$cli" distclean -nJ3 ports-mgmt/pkg >"$work/$cli.clean"
    sed -E 's/^\[[0-9:]+\] //' "$work/$cli.clean" >"$work/$cli.normal"
done
cmp "$work/reference.normal" "$work/candidate.normal"
test -f "$work/distfiles/obsolete"
rm "$work/distfiles/obsolete"
# Reuse the five redirects from test/bulk-MOVED-*.sh, including a
# flavor that was merged into the new default and one renamed to bar.
for flavor in plain bar all optional optional2; do
    origin=misc/freebsd-release-manifests-OLD-MOVED
    if [ "$flavor" != plain ]; then origin=$origin@$flavor; fi
    check_plan "moved-$flavor" omnibus "$origin"
done
echo "MOVED and flavor plans passed"
# Both testport-all-flavors-failure cases must exit before writing logs.
for mode in all implicit; do
    target=misc/freebsd-release-manifests
    default_all=yes
    if [ "$mode" = all ]; then target=$target@all; default_all=no; fi
    for cli in reference candidate; do
        rc=0
        label=invalid-$mode-$cli
        "$cli" -s "FLAVOR_DEFAULT_ALL=$default_all" -s "BUILDNAME=$label" testport -nj migration -O omnibus "$target" >"$work/$cli.out" 2>"$work/$cli.err" || rc=$?
        test "$rc" = 1
        test ! -e "$logs/$label"
        sed -E 's|^\[[0-9:]+\] ||; s|Error: /[^ ]*/share/poudriere/([^/]+)\.sh:[^:]+:[0-9]+:[ ]*|Error: \1: |' "$work/$cli.err" >"$work/$cli.error"
    done
    for cli in reference candidate; do
        grep -q '^\[Dry Run\] Error: .*multiple flavors' "$work/$cli.error"
        grep -q 'bulk -t' "$work/$cli.error"
    done
done
echo "Multiple-flavor testport rejection passed"
check_plan direct subpkg 'misc/subpkg-plain~extra'
check_plan cold subpkg misc/subpkg-dep
reference bulk -j migration -O subpkg -B first misc/subpkg-dep
hash=$(sha256 -q "$repo/All/pkg-2.1.0.pkg")
check_plan warm subpkg misc/subpkg-dep
candidate bulk -j migration -O subpkg -B second misc/subpkg-dep
test "$(sha256 -q "$repo/All/pkg-2.1.0.pkg")" = "$hash"
test "$(readlink "$logs/latest-done")" = second
test "$(cat "$repo/.buildname")" = second
test "$(cat "$repo/.jailversion")" = 14.5-RELEASE
for archive in pkg-2.1.0 subpkg-plain-1.0 subpkg-plain-extra-1.0 subpkg-dep-1.0; do
    test -s "$repo/All/$archive.pkg"
done
reference status -afHc | grep -q second
# Exercise an interrupted atomic repository independently of the live tree.
live=$(readlink "$repo/.latest")
done_link=$(readlink "$logs/latest-done")
for cli in reference candidate; do
    mkdir "$repo/.building"
    cp -Rp "$repo/.latest/." "$repo/.building/"
    "$cli" pkgclean -j migration -Ay
    test ! -e "$repo/.building/All/pkg-2.1.0.pkg"
    test -s "$repo/.latest/All/pkg-2.1.0.pkg"
    test "$(readlink "$repo/.latest")" = "$live"
    mv "$repo/.building" "$work/cleaned-$cli"
done
# Fail before publishing a maintenance generation. A retry must not
# inherit a leaked private stage or change the current repository.
mkdir -p "$etc/poudriere.d/hooks"
echo 'exit 1' >"$etc/poudriere.d/hooks/pkgrepo.sh"
if candidate repo -j migration; then exit 1; fi
if candidate pkgclean -j migration -yC -O subpkg misc/subpkg-dep; then exit 1; fi
rm "$etc/poudriere.d/hooks/pkgrepo.sh"
test "$(readlink "$repo/.latest")" = "$live"
test -z "$(find "$repo" -maxdepth 1 \( -name '.real_repo-*' -o -name '.real_clean-*' \) -print)"
reference bulk -NN -j migration -O subpkg -B shell-pending misc/subpkg-dep
test "$(readlink "$logs/latest-done")" = "$done_link"
candidate bulk -NN -j migration -O subpkg -B go-pending misc/subpkg-dep
test "$(readlink "$logs/latest-done")" = "$done_link"
test -s "$repo/.real_go-pending/All/pkg-2.1.0.pkg"
cmp "$repo/.building/All/pkg-2.1.0.pkg" "$repo/.real_go-pending/All/pkg-2.1.0.pkg"
test "$(cat "$logs/go-pending/.poudriere.stats_built")" -lt 3
test "$(readlink "$repo/.latest")" = "$live"
candidate bulk -j migration -O subpkg -B cross-name misc/subpkg-dep
test "$(readlink "$logs/latest-done")" = cross-name
test ! -e "$repo/.building"
test -d "$repo/.resumed_cross-name"
candidate bulk -NN -j migration -O subpkg -CB local-pending misc/subpkg-plain
test "$(readlink "$repo/.latest")" = .real_cross-name
test "$(cat "$logs/local-pending/.poudriere.stats_built")" = 1
candidate bulk -j migration -O subpkg -B local-resumed misc/subpkg-plain
test "$(cat "$logs/local-resumed/.poudriere.stats_built")" = 0
cmp "$repo/.real_local-pending/All/subpkg-plain-1.0.pkg" "$repo/.latest/All/subpkg-plain-1.0.pkg"
echo "Verified native recovery and failure cleanup"
# Resume an uncommitted shell generation after its last completed job.
# Use a separate master so this cold build cannot take warm cache hits.
reference bulk -NN -j migration -z resume -O subpkg -B interrupted misc/subpkg-dep
resume_log=$logs-resume/interrupted
resume_repo=$repo-resume
results=$resume_log/.poudriere.ports.built
test -s "$resume_repo/.building/All/subpkg-dep-1.0.pkg"
test ! -e "$resume_log/.plan.json"
grep -v '^misc/subpkg-dep ' "$results" >"$work/completed"
test "$(wc -l <"$work/completed")" -eq 2
cp "$work/completed" "$results"
rm "$resume_repo/.building/All/subpkg-dep-1.0.pkg"
echo stopped:sigterm: >"$resume_log/.poudriere.status"
cp "$resume_log/.poudriere.started" "$work/started"
cp "$resume_log/logs/pkg-2.1.0.log" "$work/pkg.log"
candidate bulk -j migration -z resume -O subpkg -B interrupted misc/subpkg-dep
cmp "$work/started" "$resume_log/.poudriere.started"
cmp "$work/pkg.log" "$resume_log/logs/pkg-2.1.0.log"
grep -v '^misc/subpkg-dep ' "$results" >"$work/restored"
cmp "$work/completed" "$work/restored"
test "$(wc -l <"$results")" -eq 3
test "$(cat "$resume_log/.poudriere.stats_built")" = 3
test -s "$resume_log/.poudriere.dbid"
test -s "$work/data/state/migration-default-resume/poudriere.db"
test -s "$resume_repo/All/subpkg-dep-1.0.pkg"
test ! -e "$resume_repo/.building"
test -d "$resume_repo/.resumed_interrupted"
echo "Resuming a shell build with subpackages passed"
candidate bulk -j migration -z resume -C -O subpkg -B split misc/subpkg-dep misc/subpkg-plain
split=$logs-resume/split
grep -q '^misc/subpkg-plain subpkg-plain-1.0 ' "$split/.poudriere.ports.built"
grep -q '^misc/subpkg-plain~extra subpkg-plain-extra-1.0 ' "$split/.poudriere.ports.built"
grep -qx 'build:subpkg-dep-1.0 run:subpkg-plain-extra-1.0' "$split/.poudriere.pkg_deps%"
candidate bulk -nj migration -z resume -O subpkg -B warm-split misc/subpkg-dep misc/subpkg-plain >"$work/split"
grep -q 'No packages would be built' "$work/split"
echo "Separate primary and subpackage jobs passed"
# Test both directions. The reference must be able to read and republish
# the Go generation before the next switch.
reference ports -c -m null -p misc -M "$ports/misc"
echo PKG_NO_VERSION_FOR_DEPS=yes >>"$etc/poudriere.conf"
for name in libraries inspect; do
    reference bulk -Sj migration -O misc -B "$name" devel/true devel/true-buildrun-deps
done
candidate bulk -Sj migration -O misc -B migrated devel/true devel/true-buildrun-deps
for field in setname overlays stats_inspected stats_queued stats_failed stats_built 'pkg_deps%' 'pkg_deps.dot%' 'pkg_deps.ptsort%' 'pkg_deps_priority%'; do
    cmp "$logs/inspect/.poudriere.$field" "$logs/migrated/.poudriere.$field"
done
test "$(cat "$logs/migrated/.poudriere.stats_inspected")" = 2
test "$(cat "$repo/.buildname")" = migrated
sh "$(dirname "$0")/test-web-freebsd.sh" "$new" "$logs" inspect migrated "$work/data/state/migration-default"
for cli in reference candidate; do
    "$cli" -s HTML_JSON_UPDATE_INTERVAL=0 bulk -Snj migration -O misc -B "disabled-$cli" devel/true >"$work/disabled-$cli"
    grep -q 'HTML UI updates are disabled by HTML_JSON_UPDATE_INTERVAL being 0' "$work/disabled-$cli"
    dir=$logs/disabled-$cli
    test -f "$dir/.data.json"
    test ! -s "$dir/.data.json"
    test -f "$dir/.data.mini.json"
    test ! -s "$dir/.data.mini.json"
    test ! -e "$dir/.poudriere.snap_now"
    test -s "$dir/build.html"
done
if mount -p | grep -Fq "$work/"; then exit 1; fi
chflags -R -P 0 "$work"
rm -rf "$work"
echo "Cold and warm plans, dependency graphs, repository migration and library inspections passed"
