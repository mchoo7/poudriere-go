# Building packages

## First build

Use an [installed copy](README.md) on a disposable FreeBSD host. Run the
following as root with an existing ports checkout at `/usr/ports`. Replace
the archive path and release with a matching, verified FreeBSD base archive
for your architecture.

```sh
work=$(mktemp -d /var/tmp/poudriere.XXXXXXXX)
export POUDRIERE_ETC="$work/etc"
mkdir -p "$POUDRIERE_ETC/poudriere.d" "$work/distfiles"
cat >"$POUDRIERE_ETC/poudriere.conf" <<EOF
NO_ZFS=yes
BASEFS=$work
DISTFILES_CACHE=$work/distfiles
PARALLEL_JOBS=2
EOF

poudriere jail -c -j example -v 14.5-RELEASE -m tar=/path/to/base.txz
poudriere ports -c -p default -m null -M /usr/ports
poudriere bulk -j example -p default -n ports-mgmt/pkg
poudriere bulk -j example -p default -B first ports-mgmt/pkg
```

The `null` method registers the checkout in place. The dry run (`-n`)
records a plan and advances `latest`, leaving the repository and
`latest-done` unchanged. The final command builds the package.

For a single port, `poudriere testport -j example -o misc/figlet` checks
packaging, installation and removal. The target package stays private.
Dependencies can be published. See [poudriere-testport(8)](man/poudriere-testport.8)
and [poudriere-bulk(8)](man/poudriere-bulk.8) for the full options.

To return to the system configuration in this shell, run
`unset POUDRIERE_ETC`. The example's configuration and data remain in
`$work`.

## Configuration

Poudriere sources `poudriere.conf` and `poudriere.d/poudriere.conf` from
the configuration directory. Set it with `POUDRIERE_ETC` or use `-e` before
the command. Global `-s NAME=value` supplies a default. Configuration and
hooks execute as shell code, so keep them under administrator control.

For `-j example -p default -z debug`, matching files in `poudriere.d/`
are sourced in this order, skipping missing files.

```text
debug-poudriere.conf
default-poudriere.conf
example-poudriere.conf
default-debug-poudriere.conf
example-default-poudriere.conf
example-debug-poudriere.conf
example-default-debug-poudriere.conf
```

Omitting `-p` still selects the default ports tree but skips tree-specific
`poudriere.conf` overrides. See the [sample configuration](../etc/poudriere.conf.sample)
for ZFS, caching, limits and networking, and the [hook samples](../etc/poudriere.d/hooks/)
for build notifications.

## Monitor and resume

A **master** identifies a jail, ports tree and optional set, for example
`example-default-debug`. Under `POUDRIERE_DATA` (normally `$BASEFS/data`),
each master has its own database at `state/<master>/poudriere.db`. Logs
remain in `logs/bulk/<master>/<build>/`. Published packages default to
`packages/<master>/`.

- Press Ctrl+T on FreeBSD or run `poudriere status -b` to inspect active jobs.
- To cancel a build, run `poudriere jail -k` with the same jail, tree and set.
- To resume, repeat the build with the same `-B` name, origins, selectors
  and settings. A new name starts a separate history. With atomic repositories,
  it can reuse verified packages from an interrupted or uncommitted build,
  including a shell `.building` tree. Pass `-c` for a clean build.
- `bulk -NN` leaves the repository unpublished and preserves `latest-done`.

On the next native build Poudriere reclaims abandoned workers and closes
unfinished attempts. Reusing the build name starts a new run. The coordinator
checks the saved plan and verifies staged output digests before accepting
completed jobs. It checks the requested origins, resolved dependencies,
options, package selection, fetch settings, builder environment and QA
policy. Worker counts and reporting settings can change between runs.
Before retrying an interrupted job it discards unverified
outputs from the staging repository. If the plan or a committed package
has changed, keep the old logs and use a new name.
Earlier Go journals in `.plan.json` and `.results/` are imported on resume.
The next writer upgrades older SQLite databases. Older builds can lack
options, distfiles and error messages. If only the initial queue size was
recorded, reports use the original `.poudriere.ports.tobuild` list until
a validated resume supplies the missing entries. The first compatible
resume of a database without a separate build policy hash records one
for future checks.

When resuming a build from the original Poudriere, stop its coordinator
and workers first. Keep the logs and the matching `.building` directory
for an atomic repository. Both installations must share `SHARED_LOCK_DIR`.
After publication, review the saved `.resumed_BUILDNAME` directory before
removing it.

Back up the repository before changing `ATOMIC_PACKAGE_REPOSITORY`.
Conversion can temporarily require space for both layouts. In flat mode
readers can see a partially published update.

### Storage and backups

Keep `$POUDRIERE_DATA/state` on local storage, even when serving packages
or logs from NFS. Stop writers and [back up state, logs and repositories
together](sqlite.md#what-to-keep) to preserve the ability to resume.

Use `poudriere logclean` to remove logs and their build listings.
SQLite [retains results for port trends](sqlite.md#logs-and-history)
after the logs expire.

Setting `HTML_JSON_UPDATE_INTERVAL=0` disables JSON updates. The coordinator
still records resource samples in SQLite during a build, so the live
console can show activity without generating JSON files on each update.

### Optional ports metadata cache

Set `PORTS_METADATA_CACHE=yes` in `poudriere.conf` to reuse port metadata
queries across builds. This defaults to off. Enable it only when the
answers to `make -V` are reproducible. Leave it off for makefiles that
read changing external inputs such as the time or files outside the tree.

The cache checks Git revisions of the ports tree and overlays, jail and
architecture details, make settings, saved options and planning flags.
Changing the Git revision of any tree invalidates the whole cache. Dirty
or unversioned trees and metadata hooks bypass it. The build still
resolves the graph and checks the repository on each invocation.

## Jails and images

To build a jail from source, use `jail -m src=/usr/src -b`. Add
`-B -K GENERIC` to build a kernel and publish base packages under
`$POUDRIERE_DATA/images/<jail>-repo`. Without `-b`, the source method
expects an existing object tree. See [poudriere-jail(8)](man/poudriere-jail.8).

For [image creation](man/poudriere-image.8), the pre-build script (`-B`)
and post-build script (`-A`) share a shell. The first can set `EXTRADIR`
or define a custom `INSTALLWORLD` function. The second can edit
`$WORLDDIR` before export.

## Optional services

`poudriered` accepts [queue requests](man/poudriere-queue.8) over a Unix
socket. Review [the sample access rules](../etc/poudriered.conf.sample)
before creating `poudriered.conf`, and match the socket to `QUEUE_SOCKET`.
Queue acceptance confirms submission. Check the build log for the outcome.
Stopping the daemon discards pending jobs.

`poudriere daemon` runs the separate file queue in `WATCHDIR`. The
[web console](web.md) runs independently of both queues.
