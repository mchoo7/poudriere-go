#!/bin/sh
# Run the same site scripts and compare the values they see and the files
# they place in an image. The shell trace must include the site commands.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" = 2 ] || { echo "usage: $0 reference candidate" >&2; exit 64; }
old=$(realpath "$1")
new=$(realpath "$2")
work=$(mktemp -d "${TMPDIR:-/var/tmp}/pd-site.XXXXXXXX")
echo "Using $work"
cd "$work"
mkdir -p etc/poudriere.d/jails/site base/etc base/var/tmp overlay/etc out
printf 'BASEFS=%s\nNO_ZFS=yes\nUSE_TMPFS=no\n' "$work" >etc/poudriere.conf
echo "$work/base" >etc/poudriere.d/jails/site/mnt
echo amd64 >etc/poudriere.d/jails/site/arch
cp /etc/master.passwd /etc/login.conf base/etc/
echo site >overlay/etc/from-overlay
cat >pre <<'PRE'
HOSTNAME=
EXTRADIR=$BASEFS/overlay
site_install() {
    install_world
    printf '%s\n' "$IMAGESIZE" "$SWAPSIZE" "$SWAPBEFORE" "$ZFS_SEND_FLAGS" "$ZFS_POOL_NAME" \
        "$ZFS_BEROOT_NAME" "$ZFS_BOOTFS_NAME" "$(get_pkg_abi)" "$(get_uefi_bootname)" >"$WORLDDIR/etc/site"
}
INSTALLWORLD=site_install
PRE
cat >post <<'POST'
test "$(cat "$WORLDDIR/etc/from-overlay")" = site
echo site_finished >>"$WORLDDIR/etc/site"
POST
for side in old new; do
    exe=$old
    if [ "$side" = new ]; then exe=$new; fi
    "$exe" -e "$work/etc" -x image -j site -s 2g -b -w 4m -B pre -A post -R Rec -n "$side" -t tar -o out \
        >"$side.out" 2>"$side.trace" || { tail -20 "$side.trace"; exit 1; }
    grep -q 'echo site_finished' "$side.trace"
    tar -xOf "out/$side.txz" ./etc/site >"$side.values"
    grep -qx site_finished "$side.values"
done
diff -u old.values new.values
echo "Image script settings, trace and staged files match"
