#!/bin/sh
# Test repository selection and source build targets without external services.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" = 1 ] || [ "$#" = 2 ] || { echo "usage: $0 executable [scratch-zpool]" >&2; exit 64; }
bin=$(realpath "$1")
work=$(mktemp -d /var/tmp/pd-sources.XXXXXXXX)
echo "Using $work"
etc=$work/etc
mkdir -p "$etc/poudriere.d" "$work/source" "$work/world/usr/bin" "$work/release"
cat >"$etc/poudriere.conf" <<CONF
BASEFS=$work
NO_ZFS=yes
MAKEWORLDARGS="CHECKARG=present"
CONF
run() {
    "$bin" -e "$etc" "$@"
}
cp /usr/bin/make "$work/world/usr/bin/"
mkdir -p "$work/source/sys/$(uname -m)/conf" "$work/source/sys/conf" "$work/source/.git"
touch "$work/source/sys/$(uname -m)/conf/GENERIC"
printf 'REVISION="15.1"\nBRANCH="RELEASE"\n' >"$work/source/sys/conf/newvers.sh"
for file in make.conf src.conf src-env.conf; do
    echo '# global' >"$etc/poudriere.d/$file"
    echo '# set' >"$etc/poudriere.d/test-$file"
    echo '# jail' >"$etc/poudriere.d/srcfixture-$file"
done
cat >"$work/source/Makefile" <<'MAKE'
buildworld buildkernel installworld installkernel distrib-dirs distribution packages update-packages delete-old delete-old-libs:
	@for file in "${__MAKE_CONF}" "${SRCCONF}" "${SRC_ENV_CONF}"; do test "$$(paste -sd, "$$file")" = '# global,# set,# jail' || exit 1; done
	@test "${CHECKARG}" = present
	@echo "${.TARGET} ${KERNCONF}" >>"${.CURDIR}/targets"
.if make(installworld)
	@test "${DB_FROM_SRC}" = 1
	@mkdir -p "${DESTDIR}/usr/bin" "${DESTDIR}/usr/include/sys"
	@echo '#define __FreeBSD_version 1501000' >"${DESTDIR}/usr/include/sys/param.h"
	@cp /usr/bin/make "${DESTDIR}/usr/bin"
.endif
MAKE
run jail -c -z test -j srcfixture -m "src=$work/source" -bBJ2 -K GENERIC
test "$(cat "$etc/poudriere.d/jails/srcfixture/method")" = "src=$work/source"
test "$(cat "$etc/poudriere.d/jails/srcfixture/version")" = "15.1-RELEASE 1501000"
dest=$work/jails/srcfixture/usr/src
test ! -e "$dest/.git"
test ! -e "$work/jails/srcfixture/etc/make.conf"
# A source .cpignore enables per-directory exclusions. Hard links must
# stay together in the copy without sharing an inode with the host.
src=$work/source
mkdir "$src/sub"
echo ignored >"$src/.cpignore"
echo '*.tmp' >"$src/sub/.cpignore"
touch "$src/ignored" "$src/sub/file.tmp" "$src/sub/keep" "$src/root.tmp"
ln "$src/sub/keep" "$src/link"
ln -s sub/keep "$src/symlink"
printf 'REVISION="15.1"\nBRANCH="RELEASE-p1"\n' >"$work/source/sys/conf/newvers.sh"
run jail -ub -z test -j srcfixture -J2
test ! -e "$dest/ignored"
test ! -e "$dest/sub/file.tmp"
test ! -e "$dest/sub/.cpignore"
test -f "$dest/root.tmp"
test "$dest/link" -ef "$dest/sub/keep"
test ! "$dest/link" -ef "$src/link"
test "$(readlink "$dest/symlink")" = sub/keep
test "$(cat "$etc/poudriere.d/jails/srcfixture/version")" = "15.1-RELEASE-p1 1501000"
# Relocate only the CLI. It must find cpdup on PATH when its private
# copy is missing, but never retry a failed copy through PATH.
(
    mkdir -p "$work/bin" "$work/libexec/poudriere"
    install -m 0555 "$bin" "$work/bin/poudriere"
    export PATH="${bin%/*}/../libexec/poudriere:${bin%/*}:$PATH"
    bin=$work/bin/poudriere
    run jail -u -z test -j srcfixture -J2
    test "$dest/link" -ef "$dest/sub/keep"
    printf '#!/bin/sh\nexit 9\n' >"$work/libexec/poudriere/cpdup"
    chmod 0555 "$work/libexec/poudriere/cpdup"
    if run jail -u -z test -j srcfixture -J2 >"$work/out.log" 2>&1; then exit 1; fi
    grep -q 'cpdup .*exit status 9' "$work/out.log"
    test "$dest/link" -ef "$dest/sub/keep"
)
[ "$(grep -c '^buildworld GENERIC' "$work/source/targets")" = 2 ]
[ "$(grep -c '^packages GENERIC' "$work/source/targets")" = 1 ]
[ "$(grep -c '^update-packages GENERIC' "$work/source/targets")" = 2 ]
[ "$(grep -c '^delete-old-libs GENERIC' "$work/source/targets")" = 2 ]
[ "$(grep -c '^distrib-dirs GENERIC' "$work/source/targets")" = 3 ]
run jail -dy -j srcfixture
test -f "$work/source/Makefile"
tar -cJf "$work/release/base.txz" -C "$work/world" .
printf 'base.txz %s\n' "$(sha256 -q "$work/release/base.txz")" >"$work/release/MANIFEST"
run jail -c -j archive -v 15.1-RELEASE -m "url=file://$work/release"
cmp "$work/jails/archive/usr/bin/make" /usr/bin/make
touch "$work/jails/archive/obsolete"
for set in src games tests; do
    touch "$work/world/$set"
    tar -cJf "$work/release/$set.txz" -C "$work/world" "$set"
    printf '%s.txz %s\n' "$set" "$(sha256 -q "$work/release/$set.txz")" >>"$work/release/MANIFEST"
done
run -s EXTRA_DISTS=tests jail -u -j archive
test ! -e "$work/jails/archive/obsolete"
for set in src games tests; do test -f "$work/jails/archive/$set"; done
echo bad >>"$work/release/src.txz"
if run jail -u -j archive; then exit 1; fi
cmp "$work/jails/archive/usr/bin/make" /usr/bin/make
run jail -dy -j archive
# Fail after installworld has left immutable files and nested mounts.
# A retry must be able to use the same name, mountpoint and dataset.
mkdir "$work/fail"
ln -s "$work/jails" "$work/alias"
cat >"$work/fail/Makefile" <<'MAKE'
installworld:
	@mkdir -p "${DESTDIR}/dev"
	@touch "${DESTDIR}/partial"
	@chflags schg "${DESTDIR}/partial"
	@mount -t devfs devfs "${DESTDIR}/dev"
	@mount -t fdescfs fdescfs "${DESTDIR}/dev/fd"
	@echo rollback-fixture
	@false
MAKE
for fs in none ${2:+"$2/${work##*/}"}; do
    if run jail -c -j retry -f "$fs" -M "$work/alias/retry" -m "src=$work/fail" >"$work/error" 2>&1; then exit 1; fi
    grep -q rollback-fixture "$work/error"
    test ! -e "$work/jails/retry"
    test ! -e "$etc/poudriere.d/jails/retry"
    run jail -c -j retry -f "$fs" -M "$work/alias/retry" -v 15.1-RELEASE -m "tar=$work/release/base.txz"
    run jail -dy -j retry
    test ! -e "$work/jails/retry"
done
if [ "$#" = 2 ]; then
    # A shell jail has no managed marker and markfs creates @clean.
    fs="$2/${work##*/}/jails/legacy"
    mkdir -p "$etc/poudriere.d/jails/legacy"
    zfs create -p -o mountpoint="$work/jails/legacy" "$fs"
    zfs snapshot "$fs@clean"
    reg="$etc/poudriere.d/jails/legacy"
    echo "$fs" >"$reg/fs"
    echo "$work/jails/legacy" >"$reg/mnt"
    echo http >"$reg/method"
    echo amd64 >"$reg/arch"
    echo 14.5-RELEASE >"$reg/version"
    date +%s >"$reg/timestamp"
    zfs snapshot "$fs@keep"
    if run -s ZPOOL="$2" -s ZROOTFS="/${work##*/}" jail -dy -j legacy; then exit 1; fi
    zfs list -t snapshot "$fs@clean" >/dev/null
    zfs destroy "$fs@keep"
    run -s ZPOOL="$2" -s ZROOTFS="/${work##*/}" jail -dy -j legacy
    if zfs list "$fs" >/dev/null 2>&1; then exit 1; fi
    test ! -e "$work/jails/legacy"
    zfs destroy "${fs%/*}"
    zfs destroy "$2/${work##*/}"
fi
# Refuse to traverse or detach an unrelated mount, even with a space
# in its path. Report both the install failure and the cleanup failure.
cat >"$work/fail/Makefile" <<'MAKE'
installworld:
	@mkdir -p "${DESTDIR}/other mount"
	@mount -t nullfs "${.CURDIR}" "${DESTDIR}/other mount"
	@false
MAKE
if run jail -c -j protected -m "src=$work/fail" >"$work/error" 2>&1; then exit 1; fi
grep -q 'make installworld:' "$work/error"
grep -q 'unexpected nullfs mount at' "$work/error"
test -f "$work/jails/protected/other mount/Makefile"
umount "$work/jails/protected/other mount"
test -f "$work/fail/Makefile"
echo corrupt >>"$work/release/base.txz"
if run jail -c -j invalid -v 15.1-RELEASE -m "url=file://$work/release"; then exit 1; fi
test ! -e "$work/jails/invalid"
test ! -e "$etc/poudriere.d/jails/invalid"
abi="FreeBSD:$(uname -r | cut -d. -f1):$(uname -p)"
repo=$work/pkgbase/$abi/test
mkdir -p "$repo"
cat >"$work/manifest" <<MANIFEST
name: FreeBSD-runtime
origin: base/runtime
version: "1.0"
comment: "Fixture for pkgbase"
desc: "Minimal fixture"
maintainer: "root@localhost"
www: "https://example.invalid"
prefix: /
abi: "$abi"
files: { "/usr/bin/make": "-" }
MANIFEST
pkg-static create -r "$work/world" -M "$work/manifest" -o "$repo"
pkg-static repo "$repo"
run jail -c -j pkgt -v "$(uname -r | cut -d- -f1)-RELEASE" -m pkgbase=test -U "file://$work/pkgbase"
run jail -u -j pkgt
cmp "$work/jails/pkgt/usr/bin/make" /usr/bin/make
# Build a tar image from a separate pkgbase selection. No ports tree is
# needed for image -P when -f is absent.
mkdir -p "$work/data/images/pkgt-repo/$abi/latest" "$work/jails/pkgt/usr/lib" "$work/overlay/etc"
cp "$repo"/* "$work/data/images/pkgt-repo/$abi/latest/"
cp /usr/lib/crt1.o "$work/jails/pkgt/usr/lib/"
echo FreeBSD-runtime >"$work/packages"
echo overlay >"$work/overlay/etc/overlay"
cat >"$work/pre" <<'PRE'
shared=pre
write_marker() { echo "$shared $IMAGENAME"; }
echo pre >"$WRKDIR/world/pre"
PRE
cat >"$work/post" <<'POST'
write_marker >"$WRKDIR/world/etc/post"
POST
run -s USE_TMPFS=image image -j pkgt -P "$work/packages" -n fixture -t tar -o "$work/out" \
    -c "$work/overlay" -B "$work/pre" -A "$work/post"
test "$(tar -xOf "$work/out/fixture.txz" ./etc/post)" = "pre fixture"
tar -tf "$work/out/fixture.txz" >"$work/index"
for file in usr/bin/make pre etc/post etc/overlay; do
    grep -Fxq "./$file" "$work/index"
done
run jail -dy -j pkgt
rm -rf "$work"
echo "Source, release and pkgbase fixtures passed"
