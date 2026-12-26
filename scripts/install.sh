#!/bin/sh
# Shared by direct installation, FreeBSD Ports and local staging.
set -eu
[ "$#" = 3 ] || { echo "usage: $0 build-directory destdir prefix" >&2; exit 64; }
build=$1
dest=$2
prefix=$3
case "$prefix" in
    /*) ;;
    *) echo "PREFIX must be absolute" >&2; exit 64 ;;
esac
case "$prefix" in
    *[!a-zA-Z0-9_./+-]*|*/../*|*/..) echo "Invalid PREFIX" >&2; exit 64 ;;
esac
base=${dest%/}${prefix%/}
tools=$base/libexec/poudriere
licenses=$base/share/licenses/poudriere
if [ "$base" -ef "$build" ]; then
    echo "Installation directory cannot be the build directory" >&2
    exit 1
fi

umask 022
mkdir -p "$base/bin" "$base/sbin" "$tools" "$base/etc/rc.d" "$base/etc/poudriere.d/hooks" \
    "$base/share/man/man8" "$base/share/bash-completion/completions" \
    "$base/share/zsh/site-functions" "$licenses"
install -m 0555 "$build/libexec/poudriere/cpdup" "$tools/"
install -m 0555 "$build/bin/poudriere" "$base/bin/poudriere"
for file in "$base/sbin/poudriered" "$tools/poudriere-report"; do
    test "$base/bin/poudriere" -ef "$file" || ln -f "$base/bin/poudriere" "$file"
done

# Only samples belong to us. Leave live configuration, registrations,
# hook scripts and their directory permissions in the operator's hands.
install -m 0444 etc/*.sample "$base/etc/"
install -m 0555 etc/poudriere.d/hooks/*.sample "$base/etc/poudriere.d/hooks/"
install -m 0444 docs/man/*.8 "$base/share/man/man8/"
install -m 0444 LICENSE "$licenses/LICENSE"
install -m 0444 external/cpdup/LICENSE "$licenses/cpdup"
install -m 0444 external/libucl/COPYING "$licenses/libucl"
install -m 0444 external/go-sqlite3.LICENSE "$licenses/go-sqlite3"
install -m 0444 completions/bash/poudriere "$base/share/bash-completion/completions/"
install -m 0444 completions/zsh/_poudriere "$base/share/zsh/site-functions/"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
trap 'exit 1' HUP INT TERM
for service in poudriere_web poudriered; do
    sed "s|@prefix@|${prefix%/}|g" "rc.d/$service.in" >"$tmp/$service"
    install -m 0555 "$tmp/$service" "$base/etc/rc.d/$service"
done
echo "Installed $base/bin/poudriere"
