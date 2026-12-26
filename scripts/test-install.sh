#!/bin/sh
# Exercise the real Makefile without writing outside a disposable prefix.
set -eu
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
work=$(realpath "$work")
prefix=$work/local
dest="$work/ports stage"
build=$work/obj
stage=$work/stage
archive=$work/distribution.txz
unset POUDRIERE_ETC
run_make() {
    "${MAKE:-make}" -j4 BUILDDIR="$build" STAGE="$stage" ARCHIVE="$archive" \
        PREFIX="$prefix" DESTDIR="$dest" "$@"
}
check_programs() {
    test "$1/bin/poudriere" -ef "$1/sbin/poudriered"
    test "$1/bin/poudriere" -ef "$1/libexec/poudriere/poudriere-report"
    test -x "$1/libexec/poudriere/cpdup"
    test ! -e "$1/libexec/poudriere/poudriere-ucl"
    "$1/bin/poudriere" version | grep -qx poudriere-git-3.4.99
    "$1/bin/poudriere" --help >"$work/help" 2>"$work/help.err"
    test ! -s "$work/help.err"
    grep -q '^    web ' "$work/help"
}
run_make
check_programs "$build"
run_make install
base=$dest$prefix
check_programs "$base"
test ! -e "$prefix"
test ! -e "$base/etc/poudriere.conf"
test ! -e "$base/etc/poudriered.conf"
test -s "$base/etc/poudriere.conf.sample"
test -s "$base/etc/poudriered.conf.sample"
test -s "$base/share/man/man8/poudriere.8"
test -s "$base/share/licenses/poudriere/libucl"
test -s "$base/share/licenses/poudriere/go-sqlite3"
grep -Fq "$prefix/sbin/" "$base/etc/rc.d/poudriered"
grep -Fq "$prefix/bin/poudriere" "$base/etc/rc.d/poudriere_web"
printf 'NO_ZFS=yes\nBASEFS=/operator\n' >"$base/etc/poudriere.conf"
echo 'foreground=true' >"$base/etc/poudriered.conf"
echo '# operator' >"$base/etc/poudriere.d/hooks/bulk.sh"
run_make install
check_programs "$base"
grep -qx 'BASEFS=/operator' "$base/etc/poudriere.conf"
grep -qx 'foreground=true' "$base/etc/poudriered.conf"
grep -qx '# operator' "$base/etc/poudriere.d/hooks/bulk.sh"
# PREFIX is the runtime configuration root. DESTDIR is never compiled in.
mkdir -p "$prefix/etc"
printf 'NO_ZFS=yes\nBASEFS=/runtime\n' >"$prefix/etc/poudriere.conf"
# shellcheck disable=SC2016
"$base/bin/poudriere" api 'echo "$BASEFS"' | grep -qx /runtime
# shellcheck disable=SC2016
"$base/bin/poudriere" -e "$base/etc" api 'echo "$BASEFS"' | grep -qx /operator
run_make stage
check_programs "$stage$prefix"
touch "$stage/stale"
run_make dist
test ! -e "$stage/stale"
mkdir "$work/unpacked"
tar -xf "$archive" -C "$work/unpacked"
check_programs "$work/unpacked$prefix"
test ! -e "$work/unpacked/.poudriere-stage"
test ! -e "$work/unpacked$prefix/etc/poudriere.conf"
cmp "$build/bin/poudriere" "$work/unpacked$prefix/bin/poudriere"
cmp docs/man/poudriere-web.8 "$work/unpacked$prefix/share/man/man8/poudriere-web.8"
run_make clean
test ! -e "$build"
test ! -e "$stage"
test ! -e "$archive"
check_programs "$base"
# Never clean unrelated paths when build variables are overridden.
mkdir "$build" "$stage"
touch "$build/keep" "$stage/keep" "$archive"
run_make clean
test -f "$build/keep"
test -f "$stage/keep"
test -f "$archive"
echo 'Parallel build, custom prefix, staged reinstall, dist and clean passed'
