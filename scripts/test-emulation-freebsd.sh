#!/bin/sh
# Use a real arm64 userland, FreeBSD pkg archive and registered binmisc
# interpreter on a disposable amd64 host. Only pkg itself is prebuilt.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
{ [ "$#" = 3 ] || [ "$#" -ge 5 ]; } || { echo "usage: $0 executable arm64-template arm64-pkg-archive [release-ports figlet-distfile [origins...]]" >&2; exit 64; }
bin=$(realpath "$1")
base=$(realpath "$2")
archive=$(realpath "$3")
ports=$(realpath "$(dirname "$0")/../test-ports")
binmiscctl lookup aarch64 >/dev/null
test "$(pkg-static query -F "$archive" '%q')" = FreeBSD:14:aarch64
name=$(pkg-static query -F "$archive" '%n-%v')
case $name in pkg-[0-9]*) ;; *) exit 64 ;; esac
work=$(mktemp -d /var/tmp/pd-arm.XXXXXX)
echo "Using $work"
etc=$work/etc
mkdir -p "$etc/poudriere.d" "$work/distfiles" "$work/bootstrap/ports-mgmt/pkg"
cp "$archive" "$work/distfiles/$name.pkg"
cat >"$etc/poudriere.conf" <<CONF
BASEFS=$work
DISTFILES_CACHE=$work/distfiles
NO_ZFS=yes
USE_TMPFS=all
PARALLEL_JOBS=${WORKLOAD_JOBS:-2}
CONF
echo ALLOW_UNSUPPORTED_SYSTEM=yes >"$etc/poudriere.d/make.conf"
# Use the prebuilt package only for bootstrapping. All targets and
# dependencies use the ports framework and execute under emulation.
cat >"$work/bootstrap/ports-mgmt/pkg/Makefile" <<PORT
PKGNAME=$name
PKGBASE=pkg
PKGFILE=/packages/All/$name.pkg
package:
	@mkdir -p /packages/All /packages/Latest
	@cp /distfiles/$name.pkg /packages/All/
	@ln -s ../All/$name.pkg /packages/Latest/pkg.pkg
PORT
run() { "$bin" -e "$etc" "$@"; }
run jail -c -j armcheck -v 14.5-RELEASE -a arm64.aarch64 -m null -M "$base"
for tree in default omnibus; do run ports -c -m null -p "$tree" -M "$ports/$tree"; done
run ports -c -m null -p bootstrap -M "$work/bootstrap"
if [ -x "$base/libexec/ld-elf32.so.1" ] && binmiscctl lookup armv7 2>/dev/null | grep -q ENABLED; then
    echo ports-mgmt/pkg >"$work/one"
    cat >"$work/check32" <<'SCRIPT'
#!/bin/sh
set -e
/libexec/ld-elf32.so.1 -v
test -s /var/run/ld-elf32.so.hints
echo "ARM32 runtime linker initialized"
SCRIPT
    run foreachport -j armcheck -f "$work/one" "$work/check32"
fi
run bulk -j armcheck -B flavors -O bootstrap -O omnibus misc/freebsd-release-manifests@all
test "$(cat "$work/data/logs/bulk/armcheck-default/flavors/.poudriere.stats_built")" = 5
test -s "$work/data/packages/armcheck-default/All/freebsd-release-manifests-FOO-20161010.pkg"
echo "Emulated arm64 package build passed"

if [ "$#" -ge 5 ]; then
    # Build unmodified ports with the emulated toolchain. Only the
    # bootstrap package uses the overlay. The tree verifies the source.
    tree=$(realpath "$4")
    if [ -n "${WORKLOAD_DISTFILES:-}" ]; then cp -R "$WORKLOAD_DISTFILES/." "$work/distfiles/"; fi
    cp "$5" "$work/distfiles/$(basename "$5")"
    shift 5
    run ports -c -m null -p release -M "$tree"
    run bulk -j armcheck -p release -B native -O bootstrap misc/figlet "$@"
    output=$work/data/packages/armcheck-release/All
    test "$(pkg-static query -F "$output"/figlet-*.pkg '%q')" = FreeBSD:14:aarch64
    tar -tf "$output"/figlet-*.pkg | grep -q 'bin/figlet$'
    for pkg in "$output"/*.pkg; do
        pkg-static query -F "$pkg" '%o %n-%v %q' >>"$work/packages"
    done
    awk '$3 != "FreeBSD:14:aarch64" && $3 != "FreeBSD:14:*" { exit 1 }' "$work/packages"
    for origin in "$@"; do
        grep -Fq "${origin%%[@~]*} " "$work/packages"
    done
    cat "$work/packages"
    run bulk -j armcheck -p release -B warm -n -O bootstrap misc/figlet "$@"
    test ! -s "$work/data/logs/bulk/armcheck-release/warm/.poudriere.ports.tobuild"
    echo "Emulated release ports compilation passed"
fi
