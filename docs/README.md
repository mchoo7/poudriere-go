# Poudriere

Poudriere builds FreeBSD packages in isolated jails. This Go implementation
runs independently of the original installation. Its built-in web console
can also display logs from existing Poudriere builds.

| To | See |
| --- | --- |
| Configure a jail, build packages or resume a build | [Building packages](builds.md) |
| View logs, export a report or query the HTTP API | [Web console](web.md) |
| Back up builds or understand what survives an interruption | [SQLite storage and recovery](sqlite.md) |
| Understand the scheduler and process boundaries | [Architecture](architecture.md) |
| Check an installation or compare it with the original | [Testing](testing.md) |

## Build from source

Run these commands from the repository root. Use Go 1.25 or newer, a C
compiler and FreeBSD make, bmake or GNU Make. The build includes
[libucl and cpdup](../external/README.md), embeds SQLite through the
pinned `go-sqlite3` module and includes the web assets. The first build
downloads the Go module. For an offline build, populate the module cache
with `go mod download` first. No SQLite package or service is needed at
runtime.

```sh
make
./build/bin/poudriere version
```

FreeBSD is required to run jail builds. On Linux you can run the console
and development tests. Fedora needs `openssl-devel` for cpdup. Systems
without `strlcpy` in libc also need the libbsd development files.

To try the console before installing, run this as a user who can read the
bulk logs and open [127.0.0.1:8080](http://127.0.0.1:8080/).

```sh
./build/bin/poudriere web --root /usr/local/poudriere/data/logs/bulk
```

## Install on FreeBSD

Build on the host architecture, even when targeting a different jail
architecture. Before replacing an installation, [test the distribution](testing.md)
with a copy of your configuration and data.

| Target | Result |
| --- | --- |
| `make check` | Runs `go vet` and the test suite with race detection. |
| `make stage` | Prepares a fresh installation under `dist/stage/`. |
| `make dist` | Stages the distribution and creates `dist/poudriere.txz`, a tar archive. |
| `make install` | Installs the programs, manuals, completions, services and sample configuration. |
| `make clean` | Removes generated build, stage and archive files. |

Run `make install` as root for a direct installation under `/usr/local`.
It preserves active configuration and hooks. To stage a FreeBSD port, use
`make install DESTDIR="$STAGEDIR" PREFIX="$PREFIX"`. The runtime configuration
directory is `$PREFIX/etc`. `DESTDIR` affects file placement only.

The [manual pages](man/) cover individual commands and options.
The [web manual](man/poudriere-web.8) covers the additional `web` command.
