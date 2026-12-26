# Web console

Run the console as an unprivileged user with read access to the bulk logs.
It refuses to serve as root. The default listener is
[127.0.0.1:8080](http://127.0.0.1:8080/). **There is no authentication.**
Keep access restricted because logs can contain sensitive information.

```sh
poudriere web --root /usr/local/poudriere/data/logs/bulk
```

Point `--root` at the directory containing masters such as
`example-default/`. When copying logs to another machine, preserve dotfiles
and relative symlinks. Use **Build history** if a master has no `latest`
link.

For indexed queries and phase links, grant the web account read access
to `$POUDRIERE_DATA/state/<master>/poudriere.db` and its `-wal` and
`-shm` files, plus search access to the parent directories. The console
opens SQLite read-only and can serve a copy of the logs without the database.
Keep the [state directory](sqlite.md#what-to-keep) outside any published
report tree.

The **Build attempts and phases** table in the log viewer links to the
corresponding byte ranges. A phase link adds `?phase=<id>` to the raw
log URL. It only works for a phase recorded for that build and file.
Use `?attempt=1` for the first attempt or `?attempt=latest` for the most
recent one. Ranges are relative to the selected section. The full log
remains available at its usual URL.

On a build page, expand the run count to compare the total elapsed time
with the time spent executing runs. The table lists interruptions and
their reasons. After an unexpected stop, the last recorded event provides
an estimate of the run end time. The **Failure** link jumps directly to the failing phase.

**Port trends** compares the most recent two recorded compilations for
each master, architecture, origin, flavor and subpackage. A new failure
follows a successful build. The slowdown filter compares two successful
builds with a nonzero baseline and requires at least a 25% increase.
Failure rates include all built and failed results, including historical
results after log cleanup. They exclude fetches, inspections and dry runs.
For a failed job, `failure_reason` contains the worker's diagnostic and
`failure_class` contains the label from log analysis when available.
The classifier reads only the failed attempt, even if the log includes
earlier attempts.
These comparisons require read access to SQLite.

An explicit root bypasses shell configuration. Otherwise the console reads
local settings once at startup and uses `$POUDRIERE_DATA/logs/bulk`.

```sh
poudriere -e /usr/local/etc web --listen 127.0.0.1:9090
```

## FreeBSD service

After installation, run these commands as root. The service runs as
`www` by default. Set `poudriere_web_account` or `poudriere_web_listen`
in `rc.conf` to change the account or listener.

```sh
sysrc poudriere_web_enable=YES
sysrc poudriere_web_root=/usr/local/poudriere/data/logs/bulk
service poudriere_web start
```

## Export a build

```sh
poudriere web --root ./bulk --master example-default \
    --build latest-done --export report.html
```

The standalone HTML file contains all package results and omits log
contents. Use a new filename or `--export -` for standard output.

## HTTP API

All routes are read-only. For a specific build, pass `mastername` and
optionally `build`, which accepts a build name, `latest` (default) or
`latest-done`. URL-encode names, especially `+` in timestamps.

| GET path | Response |
| --- | --- |
| `/api/v1/builds` | Latest builds. Use `all=1` for all history or `mastername` for one master. |
| `/api/v1/build` | Summary, counters, active jobs and machine snapshot. |
| `/api/v1/ports` | Package results, failure phases, skip reasons and impact. |
| `/api/v1/runs` | Run history, execution time, requested origins, jail details and reuse count. |
| `/api/v1/plan` | Rebuild reasons, dependencies, options, distfiles and archives with versions, ABI, sizes and digests when known. Filter by `action=scheduled`, `reused` or `trimmed`. |
| `/api/v1/trends` | Port comparisons. Filter with `status=new`, `slower` or `failed`. Use `arch` to select failures seen only on one architecture across the available masters. |
| `/api/v1/events` | Server-Sent Events for the dashboard, a master, a build or a log. |
| `/data/{master}/{build}/logs/{file}.log` | Plain text log with HTTP range support. |

List responses include `page`, `size`, `total` and `builds`, `ports` or `trends`.
Use `q` for text search and `status` for a state. Pages start at 1 and
default to 25 items, with a maximum of 200.

Sort builds by `master`, `name`, `status`, `started` or `failed`. Sort ports by
`package`, `origin`, `status`, `elapsed` or `impact`. Prefix the sort key with
`-` for descending order. This query shows failures blocking the most packages first.

```sh
curl -G http://127.0.0.1:8080/api/v1/ports \
    --data-urlencode mastername=example-default \
    --data-urlencode status=failed --data-urlencode sort=-impact
```

### Live updates

Event payloads are JSON. On `snapshot`, refresh the visible page or query
the API again. A new connection receives the current revision. A build
snapshot can include a `changed` list of up to 100 package names. Treat
this as a hint and reload the current page after reconnecting. Browsers
share a watcher for the same build. The console updates changed rows in
place when the order is stable. It reconciles the visible rows when a
filter, sort or page boundary changes, including empty results. A switch
of the `latest` link reloads the page content.

The overview and history watch a SQLite revision for each master. A change
to an older build or log cleanup also advances that revision. Legacy trees
use file timestamps.

To follow a log, supply all three parameters `mastername`, `build` and
`file` (including `.log`). Replace the displayed text on `reset` with the
last 128 KiB and add new text on `append`. A `gone` event signals missing
data. The server waits up to 30 seconds for it to return. Idle streams
send `heartbeat`.

Existing `/jail.html`, `/build.html` and `/data/` report links still work.
Legacy `.data.json` is available at the data, master and build levels,
with `.data.mini.json` at the build level. Inline reports use relative
log links. Hosted reports use `HTML_TYPE=hosted` and `URL_BASE`.
