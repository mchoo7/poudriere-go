# Architecture

The CLI coordinates builds. The queue service and the web console are
optional. A build continues if the console stops, and `poudriere status`
can read progress directly from disk.

## Processes

The [entry point](../main.go) selects a role by executable name. The
installer creates hard links to the same Go executable.

| Name | Role |
| --- | --- |
| `poudriere` | Runs CLI commands, including builds and the read-only `web` service. |
| `poudriered` | Authorizes and queues requests received over a Unix socket. |
| `poudriere-report` | Publishes build reports from recorded state. |

The [CLI](../internal/cli/) owns command parsing, hooks and lifecycle
management. [Configuration](../internal/config/) uses the host shell so
existing variable expansions and conditionals work. The daemon reads UCL
through [libucl](../external/README.md). Only trusted daemon configuration
can enable includes. Queue messages and package manifests cannot run macros.

## From an origin to a package

1. **Plan.** The [FreeBSD backend](../internal/freebsd/) queries the ports
   framework in a jail. It resolves renamed origins, overlays, flavors and
   subpackages, then checks which existing packages can be reused.
2. **Schedule.** The [engine](../internal/engine/) holds a directed acyclic
   graph in memory. Jobs enter a priority queue when their prerequisites
   are ready. Worker limits and package exclusions constrain concurrency.
   A failed prerequisite blocks dependent jobs that need its missing output.
3. **Build.** Workers run port phases through FreeBSD jail tools. Each
   worker sees its declared package inputs and stages its own outputs.
   Between jobs, a reusable jail returns to a clean ZFS snapshot or
   filesystem copy. A change in isolation requirements starts a fresh jail.
4. **Publish.** The coordinator records results and drains the workers.
   With the default atomic repository layout it switches `.latest` to
   the new generation once packages and indexes are ready.

## State and reporting

Each master has a [SQLite database](sqlite.md) for build plans, results,
repository metadata and history. Workers report phases and results to the
coordinator. It commits each result and its verified outputs before the
scheduler releases dependent jobs. The active graph stays in memory.

The CLI, [web console](web.md) and legacy JSON exporter share a
[build reader](../internal/build/). A build report reads counters, workers
and package lists in one SQLite snapshot. The exporter maintains the
`.poudriere.*` files, JSON, HTML and links used by existing tools. Original
and copied log trees remain readable through the file reader.

The web service uses Go templates and embedded assets. Server-Sent Events
refresh visible results and stream log changes independently of JSON
generation. HTTP requests never source shell configuration or start builds.
