# Testing and compatibility

Run these checks from the repository root as an ordinary user on Linux or
FreeBSD.

```sh
make check
scripts/test-install.sh
```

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
```

The archive test runs inside a clean FreeBSD base system. The ports test
uses the bundled fixtures and can fetch pkg sources. To run it offline,
pass a local `freebsd-pkg-2.1.0_GH0.tar.gz` as its third argument.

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

The first script compares exit status, stdout and stderr. The migration
test reuses a repository and registry created by the original executable.
It checks incremental plans, interrupted builds and console access to both
implementations' logs.

For a site-specific workload, use [the workload comparison](../scripts/test-workload-freebsd.sh)
with disposable copies of your jail and ports tree. It compares plans by
default. Set `WORKLOAD_BUILD=yes` to build with both engines and compare
package metadata and warm queues. The [integration scripts](../scripts/)
also cover emulation, source upgrades, images, signing and daemon access.
