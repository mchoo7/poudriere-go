#!/bin/sh
# Use trusted archives on a disposable FreeBSD host. No host filesystem is
# mounted under the chroot. Exercise the archive without the build tree.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" = 2 ] || { echo "usage: $0 poudriere.txz base.txz" >&2; exit 64; }
archive=$(realpath "$1")
base=$(realpath "$2")
root=$(mktemp -d /var/tmp/check-archive.XXXXXXXX)
pid=
cleanup() {
    if [ -n "$pid" ]; then
        kill "$pid" 2>/dev/null || :
        wait "$pid" || :
    fi
    chflags -R -P 0 "$root"
    rm -rf "$root"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
tar -C "$root" -xf "$base"
test ! -e "$root/usr/local/bin/poudriere"
tar -C "$root" -xf "$archive"
bin=/usr/local/bin/poudriere
test "$root$bin" -ef "$root/usr/local/sbin/poudriered"
test "$root$bin" -ef "$root/usr/local/libexec/poudriere/poudriere-report"
test ! -e "$root/usr/local/share/poudriere/common.sh"
test ! -e "$root/usr/local/bin/go"
tools=/usr/local/libexec/poudriere
test -s "$root/usr/local/share/licenses/poudriere/cpdup"
test -s "$root/usr/local/share/licenses/poudriere/libucl"
test -s "$root/usr/local/share/licenses/poudriere/go-sqlite3"
test ! -e "$root$tools/poudriere-ucl"
mkdir "$root/var/tmp/input" "$root/var/tmp/output"
echo "archive" >"$root/var/tmp/input/file"
chroot "$root" "$tools/cpdup" -i0 -o /var/tmp/input /var/tmp/output
cmp "$root/var/tmp/input/file" "$root/var/tmp/output/file"
printf 'BASEFS=/var/pd\nNO_ZFS=yes\nQUEUE_SOCKET=/var/run/poudriered.sock\n' >"$root/usr/local/etc/poudriere.conf"
mkdir -p "$root/var/pd/data/logs/bulk" "$root/dev"
# A regular file suffices for shell redirections during the smoke test.
touch "$root/dev/null"
run() {
    chroot "$root" /usr/bin/env -i PATH=/sbin:/bin:/usr/bin:/usr/sbin:/usr/local/bin "$bin" "$@"
}
run version | grep '^poudriere-git-3.4.99$'
# shellcheck disable=SC2016
run api 'echo "$BASEFS"' | grep -x '/var/pd'
run status -afH
run jail -l | grep JAILNAME
run ports -l | grep PORTSTREE
# Exercise the linked library against the shipped policy and a queue
# message without any build tools, private parser executable or libucl.so.
chroot "$root" /usr/local/sbin/poudriered -f -c /usr/local/etc/poudriered.conf.sample &
pid=$!
i=0
until [ -S "$root/var/run/poudriered.sock" ]; do
    kill -0 "$pid"
    i=$((i+1))
    [ "$i" -lt 100 ] || exit 1
    sleep .1
done
run queue status | grep -Fx '{"state":"idle"}'
run queue quit
wait "$pid"
pid=
echo 'Distribution archive passed in clean FreeBSD base chroot'
