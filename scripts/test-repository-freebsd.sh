#!/bin/sh
# Offline signing, binary fetch, source fallback and reverse dependency
# checks. The host needs Go, openssl and pkg-static for PKG_REPO_FROM_HOST.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" = 3 ] || { echo "usage: $0 executable base.txz pkg-distfile" >&2; exit 64; }
bin=$(realpath "$1")
base=$(realpath "$2")
pkg=$(realpath "$3")
ports=$(realpath "$(dirname "$0")/../test-ports")
work=$(mktemp -d /var/tmp/pdr.XXXXXX)
echo "Using $work"
etc=$work/etc
repo=$work/data/packages/repotest-default
logs=$work/data/logs/bulk/repotest-default
run() {
    "$bin" -e "$etc" "$@"
}
mkdir -p "$etc/poudriere.d" "$work/distfiles"
cp "$pkg" "$work/distfiles/freebsd-pkg-2.1.0_GH0.tar.gz"
cat >"$etc/poudriere.conf" <<CONF
BASEFS=$work
DISTFILES_CACHE=$work/distfiles
NO_ZFS=yes
PARALLEL_JOBS=3
USE_TMPFS=yes
CONF
echo ALLOW_UNSUPPORTED_SYSTEM=yes >"$etc/poudriere.d/make.conf"
run jail -c -j repotest -v 14.5-RELEASE -m "tar=$base"
for t in default omnibus; do run ports -c -m null -p "$t" -M "$ports/$t"; done
run bulk -j repotest -B seed -O omnibus misc/freebsd-release-manifests@all
test "$(cat "$logs/seed/.poudriere.stats_built")" = 5
cp -Rp "$repo/.latest/." "$work/mirror"

# Validate both the catalogue and the detached pkg bootstrap signature.
openssl genrsa -out "$work/key" 2048
openssl rsa -in "$work/key" -pubout -out "$work/pub"
run -s "PKG_REPO_SIGNING_KEY=rsa:$work/key" repo -j repotest
verify_key() {
    printf %s "$(sha256 -q "$repo/Latest/pkg.pkg")" |
        openssl dgst -sha256 -verify "$work/pub" -signature "$repo/Latest/pkg.pkg.pubkeysig"
    tar -tf "$repo/packagesite.pkg" | grep -q signature
}
verify_key
cat >"$work/sign" <<'SIGN'
#!/bin/sh
set -eu
read -r hash
printf 'SIGNATURE\n'
printf %s "$hash" | openssl dgst -sha256 -sign "$1" -binary
printf '\nCERT\n'
cat "$2"
printf 'END\n'
SIGN
chmod 700 "$work/sign"
run -s PKG_REPO_FROM_HOST=yes -s "SIGNING_COMMAND=$work/sign $work/key $work/pub" repo -j repotest
sha256 -q "$repo/Latest/pkg.pkg" | "$work/sign" "$work/key" "$work/pub" >"$work/expected"
cmp "$work/expected" "$repo/Latest/pkg.pkg.sig"
tar -tf "$repo/packagesite.pkg" | grep -q '\.sig'
before=$(readlink "$repo/.latest")
if run -s PKG_REPO_FROM_HOST=yes -s SIGNING_COMMAND=/usr/bin/false repo -j repotest; then exit 1; fi
test "$before" = "$(readlink "$repo/.latest")"
echo "Signing checks passed"

# Serve only fixture archives and catalogue files on an ephemeral loopback
# port. The jail uses the ordinary pkg fetch and verification path.
cat >"$work/serve.go" <<'GO'
package main
import ("net"; "net/http"; "fmt"; "os")
func main() {
    l,err:=net.Listen("tcp4","127.0.0.1:0")
    if err!=nil {panic(err)}
    fmt.Println("http://"+l.Addr().String())
    panic(http.Serve(l,http.FileServer(http.Dir(os.Args[1]))))
}
GO
go build -o "$work/serve" "$work/serve.go"
"$work/serve" "$work/mirror" >"$work/url" &
server=$!
trap 'kill "$server" || :; wait "$server" || :' EXIT
until [ -s "$work/url" ]; do kill -0 "$server"; sleep .1; done
url=$(cat "$work/url")
# Remove foo and its reverse dependency, preserving pkg and unrelated flavors.
run pkgclean -j repotest -O omnibus -yCr misc/foo
test ! -e "$repo/All/foo-20161010.pkg"
test ! -e "$repo/All/freebsd-release-manifests-FOO-20161010.pkg"
test -s "$repo/All/freebsd-release-manifests-BAR-20161010.pkg"
run bulk -j repotest -O omnibus -B binary -b "$url" misc/freebsd-release-manifests@foo
test "$(cat "$logs/binary/.poudriere.stats_fetched")" = 2
test "$(cat "$logs/binary/.poudriere.stats_built")" = 0
# Keep the exact name and version but change the runtime dependency set.
mkdir -p "$work/reduced/misc"
cp -Rp "$ports/omnibus/misc/freebsd-release-manifests" "$work/reduced/misc/"
sed -i '' '/^RUN_DEPENDS/d' "$work/reduced/misc/freebsd-release-manifests/Makefile"
run ports -c -m null -p reduced -M "$work/reduced"
run bulk -j repotest -O reduced -O omnibus -B mismatch -b "$url" -C misc/freebsd-release-manifests@foo
test "$(cat "$logs/mismatch/.poudriere.stats_fetched")" = 0
test "$(cat "$logs/mismatch/.poudriere.stats_built")" = 1
grep -q 'dependency mismatch' "$logs/mismatch/logs/freebsd-release-manifests-FOO-20161010.log"
# An unusable catalogue must fall back to source and never publish a
# partially downloaded archive.
run bulk -j repotest -O omnibus -B fallback -b "$url/missing" -C misc/foo
test "$(cat "$logs/fallback/.poudriere.stats_fetched")" = 0
test "$(cat "$logs/fallback/.poudriere.stats_built")" = 1
grep -q 'Building from source' "$logs/fallback/logs/foo-20161010.log"
echo "Binary fetch, reverse dependency and fallback checks passed"
