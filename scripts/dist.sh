#!/bin/sh
# Only stage and clean own a disposable installation tree. DESTDIR installs
# always go through install.sh directly, including those done by the ports tree.
set -eu
[ "$#" = 5 ] || exit 64
build=$2
stage=$3
archive=$4
prefix=$5
marker=$stage/.poudriere-stage
receipt=$build/.poudriere-archive

owned_stage() {
    [ -f "$marker" ] && [ ! -L "$marker" ] && [ ! -L "$stage" ] &&
        [ "$(cat "$marker")" = "poudriere stage" ]
}

# A caller can redirect ARCHIVE independently of STAGE. Only replace or
# clean a previous output from this build that is still unchanged.
owned_archive() {
    [ -f "$archive" ] && [ ! -L "$archive" ] && [ -f "$receipt" ] &&
        [ "$(cksum "$archive")" = "$(cat "$receipt")" ]
}

case "$1" in
stage)
    : "${stage:?empty STAGE}"
    if owned_stage; then
        rm -rf -- "$stage"
    elif [ -e "$stage" ] || [ -L "$stage" ]; then
        rmdir -- "$stage" || { echo "Choose a new or empty STAGE directory" >&2; exit 1; }
    fi
    mkdir -p "$stage"
    echo 'poudriere stage' >"$marker"
    scripts/install.sh "$build" "$stage" "$prefix"
    ;;
dist)
    owned_stage
    : "${archive:?empty ARCHIVE}"
    if [ -e "$archive" ] || [ -L "$archive" ]; then
        owned_archive || { echo "Choose an unused ARCHIVE path" >&2; exit 1; }
    fi
    mkdir -p "$(dirname "$archive")"
    tmp=$(mktemp "$archive.XXXXXXXX")
    trap 'rm -f "$tmp"' EXIT
    trap 'exit 1' HUP INT TERM
    if [ "$(uname -s)" = FreeBSD ]; then
        set -- --uid 0 --gid 0 --uname root --gname wheel
    else
        set -- --owner=0 --group=0 --numeric-owner
    fi
    tar "$@" --exclude=.poudriere-stage -cJf "$tmp" -C "$stage" .
    chmod 0644 "$tmp"
    mv -f "$tmp" "$archive"
    cksum "$archive" >"$receipt"
    ;;
clean)
    : "${build:?empty BUILDDIR}" "${stage:?empty STAGE}" "${archive:?empty ARCHIVE}"
    if [ -f "$build/.poudriere-build" ] && [ ! -L "$build" ]; then
        if owned_archive; then rm -f -- "$archive"; fi
        tools=$build/libexec/poudriere
        rm -f -- "$build/bin/poudriere" "$build/sbin/poudriered" \
            "$tools/poudriere-report" "$tools/cpdup" "$build/.poudriere-build" "$receipt"
        rmdir -- "$tools" "$build/libexec" "$build/bin" "$build/sbin" "$build" 2>/dev/null || :
    fi
    if owned_stage; then
        rm -rf -- "$stage"
    fi
    rmdir dist 2>/dev/null || :
    ;;
*) exit 64 ;;
esac
