#!/bin/sh
# Compare a selected workload against one pristine ports tree. The null
# method registers existing directories. Use disposable templates only.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" -ge 5 ] || { echo "usage: $0 reference candidate jail-template ports-tree origins..." >&2; exit 64; }
old=$(realpath "$1")
new=$(realpath "$2")
base=$(realpath "$3")
ports=$(realpath "$4")
shift 4
[ "$old" != "$new" ] && [ -x "$old" ] && [ -x "$new" ] && [ -f "$ports/Mk/bsd.port.mk" ] || exit 64
work=$(mktemp -d "${TMPDIR:-/var/tmp}/pd-workload.XXXXXXXX")
echo "Using $work"
etc=$work/etc
mkdir -p "$etc/poudriere.d" "$work/distfiles"
if [ -n "${WORKLOAD_DISTFILES:-}" ]; then cp -R "$WORKLOAD_DISTFILES/." "$work/distfiles/"; fi
cat >"$etc/poudriere.conf" <<CONF
BASEFS=$work
NO_ZFS=yes
DISTFILES_CACHE=$work/distfiles
PARALLEL_JOBS=4
USE_TMPFS=yes
CONF
release=$(chroot "$base" /bin/freebsd-version -u)
"$old" -e "$etc" jail -c -j workload -m null -M "$base" -v "$release"
"$old" -e "$etc" ports -c -m null -p default -M "$ports"
logs=$work/data/logs/bulk/workload-default
for side in old new; do
    bin=$old
    if [ "$side" = new ]; then bin=$new; fi
    echo "Planning $side"
    "$bin" -e "$etc" bulk -n -j workload -B "$side" "$@" >"$work/$side.out" 2>"$work/$side.err" || {
        tail -20 "$work/$side.err" >&2
        exit 1
    }
    # The first parent discovered can differ with concurrent metadata
    # lookups. Check both parents against the full graph before comparing
    # the queues with that field normalized.
    awk '
        NR==FNR { origin[$2]=$1; parent[$2]=$3; next }
        {
            sub(/^(build|run):/, "", $1)
            sub(/^(build|run):/, "", $2)
            base=origin[$1]
            sub(/@.*/, "", base)
            if ($1!=$2 && (origin[$1]==parent[$2] || base==parent[$2])) valid[$2]=1
        }
        END {
            for (pkg in origin) {
                if (parent[pkg]=="listed" || valid[pkg]) continue
                print "Missing dependency from", parent[pkg], "to", pkg > "/dev/stderr"
                bad=1
            }
            exit bad
        }
    ' "$logs/$side/.poudriere.ports.queued" "$logs/$side/.poudriere.pkg_deps%"
    for field in queued tobuild; do
        awk '$3!="listed" { $3="dependency" } { print }' "$logs/$side/.poudriere.ports.$field" >"$work/$side.rows"
        LC_ALL=C sort "$work/$side.rows" >"$work/$side.$field"
    done
    LC_ALL=C sort "$logs/$side/.poudriere.pkg_deps_trimmed%" >"$work/$side.trimmed"
    test -s "$work/$side.queued"
    wc -l "$work/$side.queued"
done
cmp "$logs/old/.poudriere.pkg_deps%" "$logs/new/.poudriere.pkg_deps%"
wc -l "$logs/new/.poudriere.pkg_deps%"
for field in queued tobuild trimmed; do
    diff -u "$work/old.$field" "$work/new.$field"
done
for file in "$logs/old"/.poudriere.stats_*; do
    cmp "$file" "$logs/new/${file##*/}"
done
echo "Workload queues and statistics match"

# A full build is opt-in so the planning check can cover large dependency
# graphs even when the host has limited time or disk space. Each set starts
# with an empty repository. Compare package identity, ABI and dependencies
# rather than build times or archive hashes from independent builds.
[ "${WORKLOAD_BUILD:-no}" = yes ] || exit 0
for side in old new; do
    bin=$old
    if [ "$side" = new ]; then bin=$new; fi
    "$bin" -e "$etc" bulk -j workload -z "$side" -B cold "$@"
    "$bin" -e "$etc" bulk -j workload -z "$side" -B warm -n "$@"
    dir=$work/data/packages/workload-default-$side/All
    test -d "$dir"
    : >"$work/$side.packages"
    for pkg in "$dir"/*.pkg; do
        pkg-static query -F "$pkg" '%o %n-%v %q' >>"$work/$side.packages"
        pkg-static query -F "$pkg" '%n-%v -> %dn-%dv' >>"$work/$side.packages"
    done
    LC_ALL=C sort -o "$work/$side.packages" "$work/$side.packages"
    test ! -s "$logs-$side/warm/.poudriere.ports.tobuild"
done
diff -u "$work/old.packages" "$work/new.packages"
echo "Package metadata and warm queues match"
