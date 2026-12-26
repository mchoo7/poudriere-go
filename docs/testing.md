# Testing and compatibility

Run these checks from the repository root as an ordinary user on Linux or
FreeBSD.

```sh
make check
scripts/test-install.sh
```

The recovery tests send `SIGKILL` to isolated child processes during
planning, a worker attempt, job completion, schema migration, repository
preparation, publication and log cleanup. Cleanup tests interrupt both
partial and complete directory removal. The parent reopens the files and
checks that recovery preserves unrelated directories and historical results.
Report tests compare SQLite exports with the file reader, then damage
the compatibility files and check that the committed results still win.
Upgrade tests cover older failure labels, subpackage digests and history
after log cleanup.

For metadata benchmarks, point `TMPDIR` at the filesystem you want to
measure. A memory-backed temporary directory hides disk synchronization
costs.

```sh
TMPDIR=/var/tmp go test ./internal/engine ./internal/freebsd ./internal/web ./internal/build \
    -run '^$' -bench 'JobJournal|PortMetadata|PortPage|TrendPage' -benchtime=100x -benchmem
```

- `JobJournal` compares four synchronized file writes per job with SQLite
  transactions, both alone and with the compatibility exports enabled.
- `PortMetadata` measures cold misses and insertion, updates and warm
  lookups for 1,000 entries. The fixture supplies the metadata normally
  obtained from `make -V`.
- `PortPage` compares the file and SQLite readers for a sorted 25-row
  page from a 30,000-job build.
- `TrendPage` compares returning all 30,000 port comparisons with returning
  a 25-row page. SQLite ranks the same 60,000 historical results in both
  cases. `-benchmem` measures Go allocations only.

These benchmarks exclude fixture setup, jail operations and compilation.

`make check` runs `go vet` and the Go race tests. The installation test
uses a temporary prefix to check packaging, reinstallation and preservation
of local settings. To use a separate BSD make, run `bmake check` and
`MAKE=bmake scripts/test-install.sh`.

## FreeBSD integration

Run `make dist` on FreeBSD. The integration tests create jails and
mounts, so run them as root on a disposable host. Use a trusted base
archive and a scratch pool for tests that use ZFS.

```sh
prefix="$PWD/dist/stage/usr/local"
bin="$prefix/bin/poudriere"
base=/path/to/14.5-RELEASE/base.txz
scripts/test-archive-freebsd.sh dist/poudriere.txz "$base"
scripts/test-ports-freebsd.sh "$bin" "$base"
scripts/test-sources-freebsd.sh "$bin"
```

The archive test runs inside a clean FreeBSD base system. The ports test
uses the bundled fixtures and can fetch pkg sources. To run it offline,
pass a local `freebsd-pkg-2.1.0_GH0.tar.gz` as its third argument.
The source test checks that a failed jail installation can be retried
with the same name. Pass a scratch pool name as its second argument
to repeat the rollback test on ZFS.

## Before switching installations

The compatibility goal is to keep existing commands, configuration, hooks,
exit codes, output and published reports usable without changes. Compare
both executables with the same inputs before deploying. Scripts that rely
on private shell functions or exact trace lines need separate checks.

```sh
ref=/reference/bin/poudriere
scripts/compare-freebsd.sh "$ref" "$bin"
scripts/test-migration-freebsd.sh "$ref" "$bin" "$base" /path/to/freebsd-pkg-2.1.0_GH0.tar.gz
```

The first script compares exit status, stdout and stderr. Errors identify
the command and, when applicable, the action (for example,
`Error: jail create: -m null requires -M to specify the existing jail root`).
The comparison checks error counts and dry-run markers. Scripts should
use the exit status instead of matching the error text.

The migration test reuses a repository and registry created by the
original executable.
It checks incremental plans, interrupted builds and console access to both
implementations' logs.

For a site-specific workload, use [the workload comparison](../scripts/test-workload-freebsd.sh)
with disposable copies of your jail and ports tree. It compares plans by
default. Set `WORKLOAD_BUILD=yes` to build with both engines and compare
package metadata and warm queues. The [integration scripts](../scripts/)
also cover emulation, source upgrades, images, signing and daemon access.
