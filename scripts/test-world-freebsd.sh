#!/bin/sh
# Offline world, kernel and pkgbase round trip on an amd64 FreeBSD 15.1
# host with matching source, the base compiler and a bootstrapped pkg.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" -ge 2 ] && [ "$#" -le 4 ] || { echo "usage: $0 executable srcdir [jobs [updated-srcdir]]" >&2; exit 64; }
bin=$(realpath "$1")
src=$(realpath "$2")
jobs=${3:-4}
case ${FULL_WORLD:-no} in
    yes) kernel=GENERIC ;;
    no) kernel=MINIMAL ;;
    *) exit 64 ;;
esac
test -f "$src/sys/amd64/conf/$kernel"
if [ "$#" = 4 ]; then
    updated=$(realpath "$4")
    test -f "$updated/sys/amd64/conf/$kernel"
fi
ports=$(realpath "$(dirname "$0")/../test-ports/default")
work=$(mktemp -d "${TMPDIR:-/var/tmp}/pd-world.XXXXXXXX")
echo "Using $work"
etc=$work/etc
mkdir -p "$etc/poudriere.d" "$work/obj" "$work/distfiles"
cat >"$etc/poudriere.conf" <<CONF
BASEFS=$work
NO_ZFS=yes
DISTFILES_CACHE=$work/distfiles
MAKEOBJDIRPREFIX=$work/obj
MAKEWORLDARGS="-s -DNO_CLEAN"
CONF
if [ "$kernel" = MINIMAL ]; then
    cat >"$etc/poudriere.d/world-src.conf" <<'CONF'
WITHOUT_CLANG=yes
WITHOUT_CLANG_BOOTSTRAP=yes
WITHOUT_LLD=yes
WITHOUT_LLD_BOOTSTRAP=yes
WITHOUT_LLDB=yes
WITHOUT_LLVM_COV=yes
WITHOUT_LLVM_TARGET_ALL=yes
WITHOUT_LLVM_BINUTILS=yes
WITHOUT_LLVM_CXXFILT=yes
WITHOUT_OPENMP=yes
WITHOUT_LIB32=yes
WITHOUT_TESTS=yes
WITHOUT_DEBUG_FILES=yes
WITHOUT_EXAMPLES=yes
WITHOUT_PROFILE=yes
WITHOUT_MAN=yes
WITHOUT_GAMES=yes
WITHOUT_BHYVE=yes
WITHOUT_KERBEROS=yes
WITHOUT_WIRELESS=yes
WITHOUT_BLUETOOTH=yes
WITHOUT_MAIL=yes
WITHOUT_BOOT=yes
MODULES_OVERRIDE=tmpfs nullfs
CONF
fi
# For a cross-version test, keep the registered source path fixed and
# replace only our copies. Never modify either supplied source directory.
if [ "$#" = 4 ]; then
    cp -Rp "$src" "$work/src"
    src=$work/src
fi
run() { "$bin" -e "$etc" "$@"; }
run ports -c -p default -m null -M "$ports"
run jail -c -j world -m "src=$src" -bB -K "$kernel" -J "$jobs"
test -s "$work/jails/world/boot/kernel/kernel"
test -s "$work/jails/world/usr/src/sys/conf/newvers.sh"
test ! -e "$work/jails/world/etc/src.conf"
test -f "$work/obj$src/amd64.amd64/toolchain-metadata.mk"
if [ "$#" = 4 ]; then
    mv "$src" "$work/previous"
    cp -Rp "$updated" "$src"
    mv "$work/obj" "$work/previous-obj"
    mkdir "$work/obj"
fi
run jail -ub -j world -J "$jobs"
cmp "$src/sys/conf/newvers.sh" "$work/jails/world/usr/src/sys/conf/newvers.sh"
test -s "$work/jails/world/boot/kernel/kernel"
run jail -i -j world
version=$(chroot "$work/jails/world" /bin/freebsd-version -u)
run jail -c -j roundtrip -v "$version" -m pkgbase=latest -U "file://$work/data/images/world-repo"
run jail -u -j roundtrip
run jail -s -j roundtrip
actual=$(jexec roundtrip-default /bin/freebsd-version -u)
run jail -k -j roundtrip
test "$actual" = "$version"
run jail -dy -j roundtrip
run jail -dy -j world
run ports -dy -p default
if mount -p | grep -Fq "$work/"; then exit 1; fi
chflags -R -P 0 "$work"
rm -rf "$work"
echo "World, kernel and pkgbase round trip passed for $version"
