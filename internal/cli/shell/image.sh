get_pkg_abi() {
    case "$arch" in
        amd64|i386) echo "$arch" ;;
        arm64.aarch64) echo aarch64 ;;
        arm.armv7) echo armv7 ;;
    esac
}
get_uefi_bootname() {
    case "$arch" in
        amd64) echo bootx64 ;;
        arm64.aarch64) echo bootaa64 ;;
        i386) echo bootia32 ;;
        arm.armv7) echo bootarm ;;
        *) echo boot ;;
    esac
}
_image_step() {
    printf '%s\000' "$1" @IMAGE_FIELDS@ >&3
    IFS= read -r _image_reply <&4 || exit 1
}
install_world() { _image_step install_world; }
install_world_from_pkgbase() { _image_step install_world_from_pkgbase; }
rawdisk_prepare() {
    _image_step rawdisk
    md=$_image_reply
}
make_esp_file() {
    _esp_path=$1 _esp_size=$2 _esp_loader=$3 _image_step esp
}
delete_image() { _image_step cleanup; md=; }
cleanup_image() { echo "Error while create image. cleaning up." >&2; delete_image; }
PRE_BUILD_SCRIPT=$1
POST_BUILD_SCRIPT=$2
: "${INSTALLWORLD:=install_world}"
CLEANUP_HOOK=cleanup_image
SKIP_PREPARE=
md=
shift 2
if [ -n "$PRE_BUILD_SCRIPT" ]; then . "$PRE_BUILD_SCRIPT"; fi
if [ -z "$SKIP_PREPARE" ] && [ "$MAINMEDIATYPE" = rawdisk ]; then rawdisk_prepare; fi
"$INSTALLWORLD"
_image_step configure
if [ -n "$POST_BUILD_SCRIPT" ]; then . "$POST_BUILD_SCRIPT"; fi
_image_step generate
exec 3>&- 4<&-
