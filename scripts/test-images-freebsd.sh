#!/bin/sh
# Exercise disk formats on a disposable host using a small non-booting tree.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] && [ "$(uname -p)" = amd64 ] || exit 69
[ "$#" = 2 ] || { echo "usage: $0 executable scratch-zpool" >&2; exit 64; }
bin=$(realpath "$1")
pool=$2
zpool list "$pool" >/dev/null
work=$(mktemp -d /var/tmp/pd-images.XXXXXXXX)
base=$work/base
dest=$work/out
etc=$work/etc
mkdir -p "$base/boot/kernel" "$base/etc" "$base/var/tmp" "$etc/poudriere.d/jails/test" "$dest"
echo "$base" >"$etc/poudriere.d/jails/test/mnt"
echo amd64 >"$etc/poudriere.d/jails/test/arch"
printf 'BASEFS=%s\nZPOOL=%s\n' "$work" "$pool" >"$etc/poudriere.conf"
for file in pmbr gptboot gptboot.efi gptzfsboot loader.efi cdboot isoboot kernel/kernel; do
    cp "/boot/$file" "$base/boot/$file"
done
run() {
    "$bin" -e "$etc" image -j test -o "$dest" -s 240m -w 4m -b "$@"
}
before=$(mdconfig -l)
pools=$(zpool list -Ho name)
mkdir -p "$base/usr/src" "$base/var/db/etcupdate"
touch "$base/usr/src/unused" "$base/var/db/etcupdate/old" "$base/etc/omit"
echo etc/omit >"$work/exclude"
for name in src.conf test-src.conf image-test-src.conf image-test-custom-src.conf; do
    echo "# $name" >"$etc/poudriere.d/$name"
    echo "# $name" >>"$work/expected"
done
cat >"$work/pre" <<'PRE'
test "$ZFS_POOL_NAME:$ZFS_BEROOT_NAME:$ZFS_BOOTFS_NAME:$ZFS_SEND_FLAGS" = zroot:ROOT:default:-Rec
test "$IMAGESIZE" = 234m
EXTRADIR="$POUDRIERED/../../test overlay"
install_custom() {
    install_world
    touch "$WORLDDIR/etc/installed"
}
INSTALLWORLD=install_custom
test "$WORLDDIR" = "$WRKDIR/world"
test "$(get_pkg_abi)" = amd64
test "$(get_uefi_bootname)" = bootx64
jail_exists "$JAILNAME"
_jget image_arch "$JAILNAME" arch
test "$image_arch" = "$arch"
cmp "$WRKDIR/src.conf" "$POUDRIERED/../../expected"
HOSTNAME=custom.local
write_marker() { echo "$IMAGENAME" >"$WORLDDIR/etc/marker"; }
if [ "$MEDIATYPE" = rawdisk ]; then
    SKIP_PREPARE=1
    IMAGESIZE=64m
    rawdisk_prepare
else
    make_esp_file "$WRKDIR/esp.img" 10 "$mnt/boot/loader.efi"
    test "$(stat -f %z "$WRKDIR/esp.img")" = 10485760
fi
PRE
mkdir -p "$work/test overlay/etc"
touch "$work/test overlay/etc/extra"
cat >"$work/post" <<'POST'
test -f "$WORLDDIR/etc/extra"
test -f "$WORLDDIR/etc/installed"
test ! -e "$WORLDDIR/usr/src/unused"
test ! -e "$WORLDDIR/var/db/etcupdate/old"
test ! -e "$WORLDDIR/etc/omit"
grep -q custom.local "$WORLDDIR/etc/rc.conf"
write_marker
POST
for type in tar rawdisk; do
    "$bin" -e "$etc" -s "PRE_BUILD_SCRIPT=$work/pre" -s "POST_BUILD_SCRIPT=$work/post" \
        image -j test -z custom -s 240m -R Rec -n prepared -t "$type" -o "$dest" -X "$work/exclude"
done
test "$(tar -xOf "$dest/prepared.txz" ./etc/marker)" = prepared
test "$(stat -f %z "$dest/prepared.img")" = 67108864
cat >"$work/abort" <<'SCRIPT'
truncate -s 64m "$WRKDIR/raw.img"
md=$(mdconfig -a -t vnode -f "$WRKDIR/raw.img")
exit 9
SCRIPT
if run -t rawdisk -n aborted -B "$work/abort"; then exit 1; fi
test ! -e "$dest/aborted.img"
test "$(mdconfig -l)" = "$before"
echo "Image script overrides, exclusions and custom rawdisk passed"
for type in dump rawdisk usb iso hybridiso iso+mfs iso+zmfs usb+mfs usb+zmfs firmware rawfirmware zrawdisk zfs zfs+raw zfs+gpt zfs+send+full+be zsnapshot; do
    run -t "$type" -n "$(echo "$type" | tr -d +)" -S v1
done
cd "$dest"
file rawdisk.img | grep -q 'Fast File system'
file dump.dump | grep -q 'dump file'
file hybridiso.iso | grep -q 'ISO 9660'
for image in iso.iso isomfs.iso isozmfs.iso; do
    etdump --format shell "$image" | grep -q efi
done
for image in usb.img usbmfs.img usbzmfs.img firmware.img firmware-upgrade.img rawfirmware.raw zrawdisk.img zfs.img zfsgpt.img zfsraw.img zfssendfullbe.be.zfs; do
    test -s "$image"
done
device=$(mdconfig -a -t vnode -f usb.img -o readonly)
trap 'mdconfig -d -u "${device#md}"' EXIT
fsck_msdosfs -n "/dev/${device}p1" | grep -q 'files,'
gpart show "$device" | grep -q freebsd-swap
mdconfig -d -u "${device#md}"
trap - EXIT
run -t zfs+send -n again -S v2 -i "$dest/zfssendfullbe.full.zfs"
test -s again.full.zfs
run -t zsnapshot -n zsnapshot -S v2 -i "$dest/zsnapshot-v1.full.img.gz"
for stream in zsnapshot-v1.full zsnapshot-v2.full zsnapshot-v2.incr; do
    gzip -t "$stream.img.gz"
    hash=$(gzip -dc "$stream.img.gz" | sha512 -q)
    grep -q "$hash" "${stream%.*}.manifest.json"
done
grep -q '"previous":"v1"' zsnapshot-latest.manifest.json
cmp zsnapshot-latest.manifest.json zsnapshot-v2.manifest.json
test "$(mdconfig -l)" = "$before"
test "$(zpool list -Ho name)" = "$pools"
if mount -p | grep -Fq "$work/"; then exit 1; fi
cd /
rm -rf "$work"
echo "Image integration passed"
