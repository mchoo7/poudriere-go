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
| `/api/v1/events` | Server-Sent Events for the dashboard, a master, a build or a log. |
| `/data/{master}/{build}/logs/{file}.log` | Plain text log with HTTP range support. |

List responses include `page`, `size`, `total` and either `builds` or `ports`.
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
the API again. A new connection receives the current revision.

To follow a log, supply all three parameters `mastername`, `build` and
`file` (including `.log`). Replace the displayed text on `reset` with the
last 128 KiB and add new text on `append`. A `gone` event signals missing
data. The server waits up to 30 seconds for it to return. Idle streams
send `heartbeat`.

Existing `/jail.html`, `/build.html` and `/data/` report links still work.
Legacy `.data.json` is available at the data, master and build levels,
with `.data.mini.json` at the build level. Inline reports use relative
log links. Hosted reports use `HTML_TYPE=hosted` and `URL_BASE`.
