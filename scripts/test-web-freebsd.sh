#!/bin/sh
# Exercise the HTTP console with the two inspection builds produced by
# test-migration-freebsd.sh. Start with a copy of the public reports.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" = 4 ] || [ "$#" = 5 ] || { echo "usage: $0 executable master-directory reference-build go-build [state-directory]" >&2; exit 64; }
bin=$(realpath "$1")
logs=$(realpath "$2")
master=${logs##*/}
old=$3
new=$4
for name in "$master" "$old" "$new"; do
    case "$name" in ''|.*|*[!A-Za-z0-9_-]*) exit 64 ;; esac
done
work=$(mktemp -d /var/tmp/pd-web.XXXXXXXX)
cleanup() {
    if [ -s "$work/pid" ]; then
        kill "$(cat "$work/pid")" 2>/dev/null || :
        i=0
        while [ -e "$work/pid" ] && [ "$i" -lt 50 ]; do
            sleep .1
            i=$((i+1))
        done
    fi
    rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
chgrp www "$work"
chmod 0750 "$work"
umask 022
install -m 0555 "$bin" "$work/poudriere"
dst=$work/bulk/$master
for build in "$old" "$new"; do
    mkdir -p "$dst/$build"
    for file in "$logs/$build"/.poudriere.* "$logs/$build"/.data*.json; do
        case "$file" in *%) continue ;; esac
        if [ -f "$file" ] && [ ! -L "$file" ]; then
            install -m 0444 "$file" "$dst/$build/"
        fi
    done
done
ln -s "$new" "$dst/latest-done"
unset HTTP_PROXY http_proxy
daemon -u www -P "$work/pid" -o "$work/output" "$work/poudriere" web \
    --root "$work/bulk" --listen 127.0.0.1:0
i=0
until grep -qs ' at http://127.0.0.1:' "$work/output"; do
    i=$((i+1))
    if [ "$i" -gt 100 ]; then cat "$work/output"; exit 1; fi
    sleep .1
done
url=$(sed -n 's/^Serving .* at //p' "$work/output")
for build in "$old" "$new" latest-done; do
    query="mastername=$master&build=$build"
    fetch -qo "$work/build" "$url/api/v1/build?$query"
    fetch -qo "$work/ports" "$url/api/v1/ports?$query&status=inspected"
    fetch -qo "$work/data" "$url/data/$master/$build/.data.json"
    fetch -qo "$work/page" "$url/build.html?$query"
    name=$build
    if [ "$build" = latest-done ]; then name=$new; fi
    for file in "$work/build" "$work/data"; do
        grep -Fq "\"buildname\":\"$name\"" "$file"
        grep -Fq '"inspected":"2"' "$file"
        for key in now elapsed loadavg; do grep -Fq "\"$key\":\"" "$file"; done
    done
    grep -Fq '"total":2' "$work/ports"
    grep -Fq 'no rebuild needed for shlib chase' "$work/ports"
    grep -Fq 'Inspected · 2' "$work/page"
done
echo "Unprivileged console, legacy JSON, build summaries and inspected package filters passed"
if [ "$#" = 5 ]; then
    # Repeat against a quiescent snapshot. Remove one projection from
    # this copy so a silent fallback to the file reader fails the test.
    state=$work/bulk/.state/$master
    mkdir -p "$state"
    for suffix in '' -wal -shm; do
        install -m 0444 "$5/poudriere.db$suffix" "$state/"
    done
    chmod 0555 "$state"
    rm "$dst/$new/.poudriere.ports.inspected"
    fetch -qo "$work/indexed" "$url/api/v1/ports?mastername=$master&build=$new&status=inspected"
    grep -Fq '"total":2' "$work/indexed"
    grep -Fq 'no rebuild needed for shlib chase' "$work/indexed"
    echo "Read-only SQLite console passed"
fi
