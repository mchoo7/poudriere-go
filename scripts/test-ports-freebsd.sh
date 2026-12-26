#!/bin/sh
# Exercise the installed CLI against a clean FreeBSD userland and a real
# ports framework. Pass an optional existing pkg distfile to run offline.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" = 2 ] || [ "$#" = 3 ] || {
    echo "usage: $0 executable base.txz [pkg-distfile]" >&2
    exit 64
}
bin=$(realpath "$1")
base=$(realpath "$2")
ports=$(realpath "$(dirname "$0")/../test-ports")
work=$(mktemp -d /var/tmp/pd-ports.XXXXXXXX)
echo "Using $work"
mkdir -p "$work/etc/poudriere.d" "$work/distfiles"
if [ "$#" = 3 ]; then
    cp "$3" "$work/distfiles/freebsd-pkg-2.1.0_GH0.tar.gz"
fi
cat >"$work/etc/poudriere.conf" <<CONF
BASEFS=$work
NO_ZFS=yes
DISTFILES_CACHE=$work/distfiles
PARALLEL_JOBS=3
CONF
echo ALLOW_UNSUPPORTED_SYSTEM=yes >"$work/etc/poudriere.d/make.conf"
run() {
    "$bin" -e "$work/etc" "$@"
}
run jail -c -j test -v 14.5-RELEASE -m "tar=$base"
run ports -c -m null -M "$ports/default"
run ports -c -m null -M "$ports/omnibus" -p omnibus
run jail -s -j test
jls -j test-default name | grep -qx test-default
test "$(realpath "$work/data/.m/test-default/ref")" = "$(jls -j test-default path)"
run jail -k -j test
test ! -e "$work/data/.m/test-default"
run bulk -j test -B first -J3:3 -O omnibus misc/freebsd-release-manifests@all
logs=$work/data/logs/bulk/test-default
repo=$work/data/packages/test-default
[ "$(cat "$logs/first/.poudriere.stats_built")" = 5 ]
grep -Fq 'phase: stage ' "$logs/first/logs/pkg-2.1.0.log"
[ -s "$repo/All/freebsd-release-manifests-FOO-20161010.pkg" ]
[ -s "$repo/Latest/pkg.pkg" ] && [ -s "$repo/meta.conf" ]
[ -s "$work/distfiles/freebsd-pkg-2.1.0_GH0.tar.gz" ]
run bulk -j test -B second -O omnibus misc/freebsd-release-manifests@all
[ "$(cat "$logs/second/.poudriere.stats_built")" = 0 ]
initial=$(sha256 -q "$repo/All/freebsd-release-manifests-BAR-20161010.pkg")
run testport -j test -B qa -O omnibus -o misc/freebsd-release-manifests@bar
[ "$(sha256 -q "$repo/All/freebsd-release-manifests-BAR-20161010.pkg")" = "$initial" ]
[ "$(cat "$logs/qa/.poudriere.stats_built")" = 1 ]
name=$(cat "$repo/.buildname")
run repo -j test
test "$(cat "$repo/.buildname")" = "$name"
test "$(cat "$repo/.jailversion")" = 14.5-RELEASE
run status -afHc | grep -q first
run web --root "$work/data/logs/bulk" --master test-default --build first --export "$work/report.html"
grep -q 'freebsd-release-manifests' "$work/report.html"
echo ports-mgmt/pkg >"$work/ports-list"
cat >"$work/print.sh" <<'SCRIPT'
#!/bin/sh
echo "$PORTSDIR $PWD $1"
SCRIPT
run foreachport -j test -f "$work/ports-list" "$work/print.sh" "two words" >"$work/each.out"
grep -q 'Ports supports: .*FLAVORS' "$work/each.out"
grep -qx '/usr/ports /usr/ports/ports-mgmt/pkg two words' "$work/each.out"
run pkgclean -y -j test -O omnibus -C misc/freebsd-release-manifests@bar
[ ! -e "$repo/All/freebsd-release-manifests-BAR-20161010.pkg" ]
[ -s "$repo/All/freebsd-release-manifests-FOO-20161010.pkg" ]
run logclean -n -a -B first
[ -d "$logs/first" ]
run logclean -y -a -B first
[ ! -d "$logs/first" ]
mkdir -p "$work/distfiles/sub/empty"
touch "$work/distfiles/sub/stale"
run distclean -ay -J 3
[ ! -e "$work/distfiles/sub" ]
[ -s "$work/distfiles/freebsd-pkg-2.1.0_GH0.tar.gz" ]
run ports -c -m null -M "$ports/subpkg" -p subpkg
run -s PKG_REPRODUCIBLE=no bulk -j test -B subpackages -O subpkg misc/subpkg-dep misc/subpkg-plain~extra
[ "$(cat "$logs/subpackages/.poudriere.stats_built")" = 3 ]
[ -s "$repo/All/subpkg-plain-1.0.pkg" ]
tar -xOf "$repo/All/subpkg-dep-1.0.pkg" +COMPACT_MANIFEST >"$work/manifest"
grep -q build_timestamp "$work/manifest"
grep -q built_by "$work/manifest"
grep -q '^misc/subpkg-plain subpkg-plain-1.0 listed$' "$logs/subpackages/.poudriere.ports.queued"
grep -q '^misc/subpkg-plain~extra subpkg-plain-extra-1.0 misc/subpkg-dep$' "$logs/subpackages/.poudriere.ports.queued"
rm "$repo/All/subpkg-plain-extra-1.0.pkg"
run bulk -j test -B repair -O subpkg misc/subpkg-dep
[ "$(cat "$logs/repair/.poudriere.stats_built")" = 2 ]
run bulk -j test -B hashed -H -O subpkg misc/subpkg-dep
[ -L "$repo/All/subpkg-plain-extra-1.0.pkg" ]
# No build records exist when adopting a repository from shell Poudriere.
legacy=$work/legacy
mkdir -p "$legacy/.real_original"
cp -Rp "$repo/.latest/." "$legacy/.real_original/"
ln -s .real_original "$legacy/.latest"
run_legacy() {
    run -s "PACKAGES=$legacy" "$@"
}
# A pre-compact repository may have only +MANIFEST and .txz names.
# Include the actual payload, even though the dry run only needs metadata.
full=$work/full
mkdir -p "$full/All"
cp -L "$repo/All/pkg-2.1.0.pkg" "$full/All/"
for name in subpkg-plain-1.0 subpkg-plain-extra-1.0; do
    tar -cJf "$full/All/$name.txz" --exclude +COMPACT_MANIFEST "@$repo/All/$name.pkg"
done
run -s "PACKAGES=$full" -s BUILDNAME=full-only bulk -nj test -O subpkg misc/subpkg-plain~extra >"$work/full-plan"
grep -q 'No packages would be built' "$work/full-plan"
test "$(readlink "$logs/latest")" = full-only
run_legacy bulk -nj test -B reuse -O subpkg misc/subpkg-plain~extra >"$work/reuse"
grep -q 'No packages would be built' "$work/reuse"
test "$(readlink "$logs/latest")" = reuse
test "$(readlink "$logs/latest-done")" = hashed
run_legacy bulk -nj test -B recheck -O subpkg misc/subpkg-dep >"$work/recheck"
grep -q 'Ports to build: misc/subpkg-dep$' "$work/recheck"
run_legacy -s HTML_TRACK_REMAINING=yes bulk -nCj test -B forced -O subpkg misc/subpkg-plain~extra >"$work/forced"
grep -q 'Ports to build: misc/subpkg-plain$' "$work/forced"
grep -q '^subpkg-plain-1.0 ready-to-run$' "$logs/forced/.poudriere.ports.remaining"
mkdir -p "$work/etc/poudriere.d/hooks"
cat >"$work/etc/poudriere.d/hooks/pkgclean.sh" <<'HOOK'
echo "$@" > "$POUDRIERE_DATA/clean-hook"
HOOK
run_legacy pkgclean -j test -yrC -O subpkg misc/subpkg-plain
grep -q '^done 1 1 0$' "$work/data/clean-hook"
test ! -e "$legacy/All/subpkg-dep-1.0.pkg"
test -s "$legacy/All/pkg-2.1.0.pkg"
rm "$work/etc/poudriere.d/hooks/pkgclean.sh"
run bulk -j test -B interactive -I -O subpkg misc/subpkg-dep
[ "$(cat "$logs/interactive/.poudriere.stats_built")" = 0 ]
jexec test-default test -f /usr/local/share/subpkg-plain/extra
run jail -k -j test
run testport -j test -B qasub -O subpkg -o misc/subpkg-plain
grep -q 'Building as nobody' "$logs/qasub/logs/subpkg-plain-1.0.log"
for phase in check-sanity pkg-depends fetch checksum extract patch configure build run-depends stage stage-qa check-plist package install check deinstall; do
    grep -Fq "phase: $phase " "$logs/qasub/logs/subpkg-plain-1.0.log"
done
mkdir -p "$work/qa/misc/leaky"
cat >"$work/qa/misc/leaky/Makefile" <<'PORT'
PORTNAME=leaky
DISTVERSION=1
CATEGORIES=misc
DISTFILES=
MAINTAINER=root@localhost
COMMENT=Leftover fixture
LICENSE=BSD2CLAUSE
NO_BUILD=yes
do-install:
.if exists(${.CURDIR}/stage-leak)
	${TOUCH} /usr/local/stage-leak
.endif
	${MKDIR} ${STAGEDIR}${PREFIX}/share/leaky
	${TOUCH} ${STAGEDIR}${PREFIX}/share/leaky/demo
.include <bsd.port.mk>
PORT
echo Fixture >"$work/qa/misc/leaky/pkg-descr"
printf '%s\n' share/leaky/demo '@postunexec /usr/bin/touch /usr/local/test-leak' >"$work/qa/misc/leaky/pkg-plist"
run ports -cp qa -m null -M "$work/qa"
# A dependency failure and a blocked target are one testport failure.
cp -R "$work/qa/misc/leaky" "$work/qa/misc/faildep"
sed -i '' -e 's/PORTNAME=leaky/PORTNAME=faildep/' -e '/^do-install:/a\
	@false
' "$work/qa/misc/faildep/Makefile"
sed -i '' '/^NO_BUILD=/a\
RUN_DEPENDS=faildep>0:misc/faildep
' "$work/qa/misc/leaky/Makefile"
rc=0
before=$(readlink "$repo/.latest")
run testport -j test -B failed-dep -O qa -o misc/leaky || rc=$?
test "$rc" = 1
test "$(readlink "$repo/.latest")" = "$before"
grep -q 'faildep-1' "$logs/failed-dep/.poudriere.ports.failed"
grep -q 'leaky-1' "$logs/failed-dep/.poudriere.ports.skipped"
# A subsequent test failure must leave successful dependencies available,
# including with COMMIT_PACKAGES_ON_FAILURE=no.
sed -i '' -e '/@false/d' -e 's|share/leaky|share/faildep|g' "$work/qa/misc/faildep/Makefile"
echo share/faildep/demo >"$work/qa/misc/faildep/pkg-plist"
cat >"$work/etc/poudriere.d/test-default-poudriere.conf" <<'CONF'
USE_TMPFS="wrkdir localbase"
TIMESTAMP_LOGS=yes
BUILDER_HOSTNAME=builder.local
BUILDNAME_FORMAT="qa%Y%m%d-%H%M%S"
CONF
rc=0
run -s COMMIT_PACKAGES_ON_FAILURE=no testport -j test -p default -O qa -o misc/leaky || rc=$?
test -s "$repo/All/faildep-1.pkg"
test ! -e "$repo/All/leaky-1.pkg"
sed -i '' '/^RUN_DEPENDS=/d' "$work/qa/misc/leaky/Makefile"
[ "$rc" = 1 ]
case $(readlink "$logs/latest") in qa2*) ;; *) exit 1 ;; esac
grep -Fq '] + /usr/local/test-leak' "$logs/latest/logs/leaky-1.log"
grep -q 'leftovers' "$logs/latest/.poudriere.ports.failed"
touch "$work/qa/misc/leaky/stage-leak"
rc=0
run -s BUILD_AS_NON_ROOT=no testport -k -B stage-leak -j test -p default -O qa -o misc/leaky || rc=$?
[ "$rc" = 1 ]
grep -q 'stage_fs_violation' "$logs/stage-leak/.poudriere.ports.failed"
grep -q '+ /usr/local/stage-leak' "$logs/stage-leak/logs/leaky-1.log"
grep -q 'phase: deinstall ' "$logs/stage-leak/logs/leaky-1.log"
# Reindex a legacy layout with no generation symlinks or Go records.
flat=$work/flat
mkdir "$flat"
cp -Rp "$repo/.latest/All" "$repo/.latest/Latest" "$flat/"
run_flat() {
    "$bin" -e "$work/etc" -s ATOMIC_PACKAGE_REPOSITORY=no -s "PACKAGES=$flat" "$@"
}
run_flat repo -j test
[ ! -L "$flat/All" ] && [ ! -e "$flat/.latest" ]
[ -s "$flat/Latest/pkg.pkg" ]
[ -s "$flat/packagesite.pkg" ]
run_flat pkgclean -j test -O subpkg -C -y misc/subpkg-dep
[ ! -e "$flat/All/subpkg-dep-1.0.pkg" ]
[ -s "$flat/All/subpkg-plain-extra-1.0.pkg" ]
run -s "PACKAGES=$flat" repo -j test
[ -L "$flat/All" ] && [ -s "$flat/.latest/All/subpkg-plain-extra-1.0.pkg" ]
run_flat repo -j test
[ ! -L "$flat/All" ] && [ ! -e "$flat/.latest" ]
[ -s "$flat/All/subpkg-plain-extra-1.0.pkg" ]
run ports -dy -p qa
run ports -c -m null -M "$ports/misc" -p misc
run ports -c -m null -M "$ports/overlay" -p overlay
build_overlay() {
    run bulk -j test -B "$1" -O overlay -O misc misc/foo@all devel/true-buildrun-deps devel/true
}
build_overlay override
[ "$(cat "$logs/override/.poudriere.stats_ignored")" = 1 ]
grep -q 'misc/foo@ignored_overlay' "$logs/override/.poudriere.ports.ignored"
build_overlay reused
[ "$(cat "$logs/reused/.poudriere.stats_built")" = 0 ]
opts=$work/etc/poudriere.d/test-default-options/devel_libtrue
mkdir -p "$opts"
echo 'OPTIONS_FILE_SET+=SHLIB_BUMP' >"$opts/options"
build_overlay bumped
[ -s "$repo/All/libtrue-20170609,9.pkg" ]
[ "$(cat "$logs/bumped/.poudriere.stats_built")" = 3 ]
grep -q '^devel/true ' "$logs/bumped/.poudriere.ports.built"
grep -q '^devel/true-buildrun-deps ' "$logs/bumped/.poudriere.ports.built"
# The dependency versions are omitted by pkg. The scheduler must wait
# for libtrue before deciding whether its consumers still link.
inspect_build() {
    name=$1
    shift
    run -s PKG_NO_VERSION_FOR_DEPS=yes bulk -Sj test -B "$name" "$@" -O misc devel/true devel/true-buildrun-deps
}
inspect_build versionless -C
tar -xOf "$repo/All/true-buildrun-deps-20170609.pkg" +COMPACT_MANIFEST >"$work/no-version"
grep -q '"libtrue":{"origin":"devel/libtrue"}' "$work/no-version"
inspect_build unchanged
[ "$(cat "$logs/unchanged/.poudriere.stats_inspected")" = 2 ]
[ "$(cat "$logs/unchanged/.poudriere.stats_built")" = 0 ]
grep -q 'no rebuild needed for shlib chase' "$logs/unchanged/.poudriere.ports.inspected"
rm "$opts/options"
inspect_build relink
[ "$(cat "$logs/relink/.poudriere.stats_built")" = 3 ]
grep -q 'no longer provides libtrue.so.1' "$logs/relink/logs/true-20170609.log"
inspect_build after
[ "$(cat "$logs/after/.poudriere.stats_inspected")" = 2 ]
[ "$(cat "$logs/after/.poudriere.stats_built")" = 0 ]
run bulk -Snj test -B switched -O misc devel/true-buildrun-deps
grep -q '^devel/true-buildrun-deps ' "$logs/switched/.poudriere.ports.tobuild"
run ports -dy -p overlay
run ports -dy -p misc
run ports -dy -p subpkg
run ports -dy -p omnibus
# Another installation's jail can also use a tree named default.
other=pdother$$-default
jail -c persist "name=$other" "path=$work/jails/test" ip4=disable ip6=disable
trap 'jail -r "$other"' EXIT
run ports -dy
jail -r "$other"
trap - EXIT
[ -f "$ports/default/Mk/bsd.port.mk" ] && [ -f "$ports/omnibus/Makefile" ]
run jail -dy -j test
[ ! -d "$work/jails/test" ]
if mount -p | grep -Fq "$work/"; then exit 1; fi
rm -rf "$work"
echo "Ports integration passed"
