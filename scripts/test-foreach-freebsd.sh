#!/bin/sh
# Compare script inputs, selected ports and diagnostic routing on the same tree.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" = 3 ] || { echo "usage: $0 reference candidate jail-template" >&2; exit 64; }
old=$(realpath "$1")
new=$(realpath "$2")
base=$(realpath "$3")
ports=$(realpath "$(dirname "$0")/../test-ports/default")
work=$(mktemp -d "${TMPDIR:-/var/tmp}/pd-each.XXXXXXXX")
echo "Using $work"
cd "$work"
mkdir -p etc/poudriere.d/hooks distfiles
etc=$work/etc
cat >"$etc/poudriere.conf" <<CONF
BASEFS=$work
NO_ZFS=yes
USE_TMPFS=all
PARALLEL_JOBS=1
DISTFILES_CACHE=$work/distfiles
CONF
"$old" -e "$etc" jail -c -j each -v "$(chroot "$base" /bin/freebsd-version -u)" -m null -M "$base"
"$old" -e "$etc" ports -c -p default -m null -M "$ports"
cat >"each script" <<'SCRIPT'
#!/bin/sh
printf '%s %s %s %s %s\n' "$PORTSDIR" "$PWD" "$FLAVOR" "$SUBPKG" "$1"
echo first >&2
echo second >&2
SCRIPT
cat >etc/poudriere.d/hooks/foreachport.sh <<'HOOK'
#!/bin/sh
test -x "$MASTERMNT/tmp/script" || exit 1
echo "$1 $MASTERNAME" >>"$POUDRIERED/result"
HOOK
chmod +x etc/poudriere.d/hooks/foreachport.sh
printf '%s\n' ' # comment' ' /ports-mgmt/pkg@foo~doc/ notes' 'ports-mgmt/pkg' 'ports-mgmt/pkg@all' >list
echo ports-mgmt/pkg >duplicate
compare() {
    for side in old new; do
        bin=$old
        if [ "$side" = new ]; then bin=$new; fi
        "$bin" -e "$etc" foreachport -j each "$@" 'each script' 'two words' >"$side.out" 2>"$side.err" || { cat "$side.err"; exit 1; }
        sed -E 's/^\[[0-9:]+\] //' "$side.out" >"$side.script"
        sed -nE 's/^\[[0-9:]+\] (Warning: .*: (first|second))$/\1/p' "$side.err" >"$side.warnings"
        test -s "$side.warnings"
        mv "$etc/poudriere.d/result" "$side.hooks"
        grep -q '^start each-default' "$side.hooks"
        grep -q '^stop each-default' "$side.hooks"
    done
    for f in script warnings hooks; do diff -u "old.$f" "new.$f"; done
}
compare -a -f list -f duplicate
compare -J 2:1 -f list -a
echo no/such >invalid
printf '#!/bin/sh\necho failure >&2\nexit 5\n' >fail
for list in invalid duplicate absent; do
    for side in old new; do
        bin=$old
        if [ "$side" = new ]; then bin=$new; fi
        rc=0
        "$bin" -e "$etc" foreachport -j each -J 1 -f "$list" fail >"$side.out" 2>"$side.err" || rc=$?
        if [ "$list" = absent ]; then test "$rc" = 0; else test "$rc" = 1; fi
        awk '
            /Nonexistent origin listed:|nonexistent origin:/ { print "missing origin" }
            /Fatal errors encountered processing ports|failed to process ports/ { print "failed" }
            /fopen:|foreachport: open / { print "missing list" }
            /Warning: \(ports-mgmt\/pkg\): failure/ { print "script failure" }
        ' "$side.err" >"$side.diag"
        test -s "$side.diag"
    done
    diff -u old.diag new.diag
done
echo "foreachport selections, hooks and script output match"
