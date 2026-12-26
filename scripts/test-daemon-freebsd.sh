#!/bin/sh
# Run on a disposable FreeBSD host. Exercise the CLI and queue from
# a relocated copy of the complete program layout.
set -eu
[ "$(uname -s)" = FreeBSD ] && [ "$(id -u)" = 0 ] || exit 69
[ "$#" = 1 ] || { echo "usage: $0 prefix" >&2; exit 64; }
prefix=$(realpath "$1")
work=$(mktemp -d /var/tmp/pd-test.XXXXXXXX)
pid=
cleanup() {
    if [ -n "$pid" ]; then
        kill "$pid" 2>/dev/null || :
        wait "$pid" || :
    fi
    rm -rf "$work"
}
trap cleanup EXIT
trap 'exit 1' HUP INT TERM
cd "$work"
tar -cf - -C "$prefix" bin sbin libexec | tar -xf -
if ldd bin/poudriere | grep -q 'libucl\.so'; then exit 1; fi
mkdir -p etc/poudriere.d root/data/logs/bulk distfiles
cat >etc/poudriere.conf <<CONF
NO_ZFS=yes
BASEFS=$work/root
DISTFILES_CACHE=$work/distfiles
QUEUE_SOCKET=$work/socket
CONF
cat >etc/poudriered.conf <<CONF
socket "$work/socket"
pidfile "$work/pid"
logs "$work/requests"
command bulk { user "nobody" }
foreground = true
.try_include "absent.conf"
.include(glob=true) "\$CURDIR/permissions/*.conf"
CONF
mkdir -p etc/permissions
# libucl expands $CURDIR relative to the included file.
# shellcheck disable=SC2016
echo '.include(prefix=true,key=operation) "$CURDIR/../rules"' >etc/permissions/operations.conf
echo '"*" { user "root" }' >etc/rules
run() {
    env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin ./bin/poudriere -e "$work/etc" "$@"
}
[ "$(run version)" = poudriere-git-3.4.99 ]
# shellcheck disable=SC2016
[ "$(run api 'echo "$BASEFS"')" = "$work/root" ]
run status -afH
run jail -l | grep -q JAILNAME
run ports -l | grep -q PORTSTREE
for cmd in bulk testport repo audit distclean foreachport logclean pkgclean options image; do
    rc=0
    run "$cmd" -h >out 2>err || rc=$?
    [ "$rc" -eq 64 ] || { cat out err; exit 1; }
    grep -qi "$cmd" out
done

env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin POUDRIERE_ETC="$work/etc" ./sbin/poudriered &
pid=$!
i=0
until [ -S socket ]; do
    kill -0 "$pid"
    i=$((i+1))
    [ "$i" -lt 100 ] || exit 1
    sleep .1
done
[ "$(run queue status)" = '{"state":"idle"}' ]
[ "$(run queue list)" = '[]' ]
run queue bulk -j nonexistent misc/foo | grep -q "Permission denied"
# Exercise the automatic forwarder via real peer credentials. No usable
# template is registered, so the queued dry run can only fail validation.
mkdir -p etc/poudriere.d/jails/fixture etc/poudriere.d/ports/default
chmod 711 "$work"
su -m nobody -c "$work/bin/poudriere -e $work/etc testport -j fixture -o misc/foo" | grep -q 'Permission denied'
su -m nobody -c "$work/bin/poudriere -e $work/etc bulk -nj fixture misc/foo" | grep -q 'command queued'
until grep -q 'fixture' requests/bulk-*.log 2>/dev/null; do
    i=$((i+1))
    [ "$i" -lt 100 ] || { cat requests/bulk-*.log; exit 1; }
    sleep .1
done
chmod 700 "$work"
# Includes are valid in the policy but must never run in socket requests.
echo 'operation=status;' >included
printf '.include "%s/included"\n' "$work" | nc -U socket | grep -q 'Invalid request'
printf '%s\n' 'operation = status; keep = true;' \
    'command=bulk; log=/tmp/path; keep=true;' \
    'arguments=true; command=bulk; keep=yes;' \
    '{"operation":"list","keep":true}' 'operation = exit;' | nc -U socket >session
grep -Fxq '{"type":"error","message":"Client-supplied log paths are not supported"}' session
grep -Fxq '{"type":"error","message":"Expecting a string for the arguments"}' session
grep -Fxq '{"state":"idle"}' session
grep -Fxq '[]' session
# Check repeated keys and explicit arrays without the wildcard grant.
cat >etc/rules <<'RULES'
status { user "nobody"; user "root"; }
list { user ["nobody", "root"]; }
reload { user "root" }
quit { user "root" }
RULES
run queue reload | grep -q reloaded
[ "$(run queue status)" = '{"state":"idle"}' ]
[ "$(run queue list)" = '[]' ]
# A rejected reload must leave the active policy in force.
reject_reload() {
    run queue reload | grep -q 'failed to reload'
    [ "$(run queue status)" = '{"state":"idle"}' ]
}
echo 'operation "*" { invalid "root" }' >etc/permissions/broken.conf
reject_reload
rm etc/permissions/broken.conf
cp etc/poudriered.conf etc/good
echo 'command bulk { user "*"' >>etc/poudriered.conf
reject_reload
for invalid in '{ operation "*" { user "*" }' '{} command bulk { user "*" }' 'socket ='; do
    echo "$invalid" >etc/poudriered.conf
    reject_reload
done
mv etc/good etc/poudriered.conf
cat >>etc/poudriered.conf <<CONF
schedule [ { when: "$(date -u +%Y)", format: "%Y", cmd: { command: version, log: "$work/scheduled.log" } } ]
CONF
run queue reload | grep -q reloaded
until grep -qx poudriere-git-3.4.99 scheduled.log 2>/dev/null; do
    i=$((i+1))
    [ "$i" -lt 200 ] || exit 1
    sleep .1
done
# The replacement process must re-read the schedule and reacquire the
# socket. Do not send SIGHUP or reload after replacing the executable.
sed 's/scheduled.log/replaced.log/' etc/poudriered.conf >etc/next
mv etc/next etc/poudriered.conf
install -m 0555 "$prefix/bin/poudriere" ./replacement
ln -f replacement bin/poudriere
ln -f replacement libexec/poudriere/poudriere-report
mv replacement sbin/poudriered
until grep -qx poudriere-git-3.4.99 replaced.log 2>/dev/null; do
    kill -0 "$pid"
    i=$((i+1))
    [ "$i" -lt 300 ] || exit 1
    sleep .1
done
[ "$(run queue list)" = '[]' ]
run queue quit
wait "$pid"
pid=
env -i PATH=/usr/bin:/bin:/usr/sbin:/sbin ./bin/poudriere -e "$work/etc" daemon -n &
pid=$!
i=0
until [ -f root/data/daemon.pid ]; do
    kill -0 "$pid"
    i=$((i+1))
    [ "$i" -lt 100 ] || exit 1
    sleep .1
done
echo 'POUDRIERE_ARGS: version' >root/data/queue/check
until [ ! -e root/data/queue/check ]; do
    i=$((i+1))
    [ "$i" -lt 200 ] || exit 1
    sleep .1
done
grep -qx poudriere-git-3.4.99 root/data/logs/daemon/check.log
run daemon -k
wait "$pid"
pid=
echo "Installed CLI and queue passed"
