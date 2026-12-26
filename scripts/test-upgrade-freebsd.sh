#!/bin/sh
# Uses the public freebsd-update service. Both releases must still be
# available. Pass the verified base.txz of the starting release.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" = 4 ] || { echo "usage: $0 executable base.txz old-release new-release" >&2; exit 64; }
bin=$(realpath "$1")
base=$(realpath "$2")
old=$3
new=$4
case "$old$new" in *[!0-9A-Za-z.-]*) exit 64 ;; esac
work=$(mktemp -d "${TMPDIR:-/var/tmp}/pd-upgrade.XXXXXXXX")
echo "Using $work"
etc=$work/etc
media=$work/mirror/releases/$(uname -m)/$(uname -p)/$old
mkdir -p "$etc/poudriere.d" "$media" "$work/distfiles"
cp "$base" "$media/base.txz"
printf 'base.txz %s\n' "$(sha256 -q "$base")" >"$media/MANIFEST"
cat >"$etc/poudriere.conf" <<CONF
BASEFS=$work
NO_ZFS=yes
DISTFILES_CACHE=$work/distfiles
FREEBSD_HOST=file://$work/mirror
CONF
run() { "$bin" -e "$etc" "$@"; }
run jail -c -m http -j patch -v "$old"
run jail -u -j patch
before=$(chroot "$work/jails/patch" /bin/freebsd-version -u)
test "${before%-p*}" = "$old"
run jail -u -j patch -t "$new"
after=$(chroot "$work/jails/patch" /bin/freebsd-version -u)
test "${after%-p*}" = "$new"
test "$(cat "$etc/poudriere.d/jails/patch/version")" = "$new"
run jail -dy -j patch
rm -rf "$work"
echo "Jail upgrade passed from $before to $after"
