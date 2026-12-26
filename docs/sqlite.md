# SQLite storage and recovery

Poudriere stores build state in one SQLite database per **master**, the
combination of a jail, ports tree and optional set. Builds for the same
master share history and package metadata. Different masters can write
independently. The executable embeds SQLite through `go-sqlite3`, so
it needs neither a database service nor FreeBSD's private SQLite library.

## What to keep

For the master `example-default`, these paths are relative to
`$POUDRIERE_DATA` with the default repository layout.

| Path | Contents |
| --- | --- |
| `state/example-default/poudriere.db` | Plans, runs, results, repository inventories and history |
| `state/example-default/poudriere.db-wal` and `-shm` | Write-ahead log and shared index for concurrent access |
| `logs/bulk/example-default/<build>/` | Package logs, the build identity, compatibility files and reports |
| `packages/example-default/` | Package archives, indexes, staged generations, publication receipts and the `.latest` link |

**Keep the state directory on local storage** with working file locks and
shared memory. If logs or packages are on NFS, mount a local filesystem
at `$POUDRIERE_DATA/state` and use one coordinating host per master.
Keep state outside publicly served directories.

For a resumable backup, stop writers and copy state, logs and repositories
together. Preserve hidden files, links, staged generations and both SQLite
sidecar files. Committed changes can still be in the WAL. A copy of the
logs alone is sufficient for [browsing published reports](web.md).

Jail and ports registrations in `poudriere.d/` remain authoritative.
Back up configuration, hooks, signing keys, jails and ports trees separately.
Distfiles, work directories and ZFS snapshots also remain on disk.

## How a build is recorded

A **build** is the logical operation named by `-B`. Each invocation that
starts or resumes it creates a **run**. Each execution of a job creates
an **attempt**. A build can finish with failed packages. An interrupted
attempt can be retried without counting it as a failure.

| Stage | What the coordinator records |
| --- | --- |
| Planning | Requested origins, jail and tree details, effective input hashes, resolved ports, flavors, options, distfiles and dependency edges |
| Scheduling | The execution queue, priorities, expected archives and reasons for rebuilding or skipping work |
| Execution | Workers, attempts, phases, log byte ranges, failure diagnostics, counters and resource samples |
| Publication | Verified archives, package versions, ABI, dependencies, options, shared libraries and repository generations |

The full plan survives queue reduction. For example, if an application
can be reused, the compiler needed only to build it may drop out of the
queue. The [plan API](web.md#http-api) distinguishes a verified package
(`reused`) from unnecessary work (`trimmed`) and queued work (`scheduled`).
The scheduler chooses ready jobs from the in-memory graph.

Poudriere saves the plan even when the
[ports metadata cache](builds.md#optional-ports-metadata-cache) is off.
Enabling the cache reuses answers to `make -V` across builds. A cache hit
still requires dependency resolution and repository checks.

## What happens after an interruption

To [resume a build](builds.md#monitor-and-resume), repeat its original
command with the same `-B` name. This command starts `nightly` on its
first invocation and resumes it after an interruption.

```sh
poudriere bulk -j example -p default -B nightly -a
```

The coordinator uses filesystem locks and worker ownership records to
reclaim abandoned jails and mounts. A token in `.poudriere.dbid` ties
the log directory to its database rows, even if a build name is reused.
The coordinator closes unfinished attempts and checks the saved plan,
build policy and staged archives before scheduling more work. If the
plan or a committed archive has changed, start with a new build name.
The run history distinguishes planning errors, cancellations and crashes
and preserves the reason for each stop.

| Interruption point | Recovery |
| --- | --- |
| A repository copy was incomplete | Check the preparation token, device and inode before restarting the copy. |
| An archive was staged before the job committed | Discard uncommitted outputs and requeue the job. |
| The job committed before dependents started | Verify recorded digests and retain completed results, including failed, ignored and skipped jobs. |
| The repository switched before the run finished | Match the publication receipt to the visible repository and build before recording completion. |
| A final report or link was missing | Regenerate pending exports from committed results. |

One job may produce several subpackages. The coordinator records expected
outputs before a worker starts. It commits the attempt, result, verified
outputs, counters and event in one transaction before releasing dependents.
Package availability is tracked separately from the job result because
QA can fail after a usable archive has been produced.

Before publication, the coordinator verifies new and carried archives
and flushes indexes. By default, switching `.latest` publishes the whole
generation atomically. Flat repositories replace files individually,
so readers can observe a partial update.

## Logs and history

Retries append to the same package log. SQLite records the start and end
offsets of each attempt and phase. The [web console](web.md) can jump to
a failure or show a single attempt. Log streaming and HTTP range requests
read the file directly.

Use `poudriere logclean` to remove logs. The coordinator records the
directory's identity, renames it to a hidden `.logclean-*` directory and
removes it. Leave these directories in place after an interruption. The
next native build or non-dry run of `logclean` verifies their identity
under the master lock and finishes cleanup.

Cleanup removes the build from the CLI and dashboard lists along with
its plan, attempts, events and log offsets. Historical results, durations
and failure details remain available for port trends. An archive's digest
and size are shared across jobs, plans and repository generations. They
remain until the last reference expires.

## Database access and upgrades

The [storage package](../internal/storage/) serializes writes per master.
Each read pool allows up to four connections. SQLite uses WAL mode, full
synchronization, foreign keys and a five-second busy timeout. It checkpoints
automatically at 1,000 pages. The last writer also requests a passive
checkpoint on close. Active readers can keep earlier snapshots open.

Only writers apply the [versioned migrations](../internal/storage/migrations/).
The console opens the database read-only. Give its account read access to
the database and sidecars and search access to their parent directories.
The CLI and console can fall back to published files for original builds,
copied logs or inaccessible databases.

Earlier Go journals are imported on a compatible resume. An upgrade
cannot reconstruct details that the original build never recorded.

The [shared reader](../internal/build/) checks build identities when a
master directory changes. For indexed history and trends, SQLite filters
and ranks each master's rows. The console merges the leading rows needed
for the requested page. A shared watcher uses recent events for
[live updates](web.md#live-updates). Each master retains roughly 8,192
events and each build keeps its latest 3,600 resource samples.

See [testing and compatibility](testing.md) for crash tests, upgrade
coverage and metadata benchmarks.
