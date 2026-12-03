# mirrord — Architecture and Implementation Contract

This file is the contract every package is built against. Change it first, then the code.
Plan document (Persian): https://claude.ai/artifact/5u6M2v2aL84K88QEBpExRV

Reference implementation (old Python system, read-only): `/home/vpnpanel/mirror-manager`
(on the production host it lives in `/opt/mirror-manager`). Behaviour worth keeping is named
below; everything else is redesigned.

## 1. Processes

One static binary `mirrord` (Go, no CGO), subcommands:

| Command | User | Listens | Role |
|---|---|---|---|
| `mirrord agent` | root | `/run/mirrord/agent.sock` (0660 root:mirrord) | scheduler, sync runner, locks, volumes, health, notifications, site build, nginx/rsyncd file generation. **Only process that writes the DB.** |
| `mirrord panel` | `mirrord-panel` | `/run/mirrord-panel/panel.sock` (nginx proxies to it) | admin UI. Reads the agent's live WAL DB read-only (`mode=ro` through the `mirrord-ro` VFS, which opens `mirrord.db`/`-wal` read-only when write access is denied, as SQLite's unix VFS does; needs the agent running), sends commands to the agent socket. Trusts `X-Real-IP` only from the nginx worker uid (`-proxy-user`, SO_PEERCRED) or, on a TCP listener, from `-trusted-proxy` addresses; other clients count as their own address (unix: 127.0.0.1). |
| `mirrord fetcher` | `mirrord-fetch` | `unix:/run/mirrord-fetcher/fetch.sock` (0660, group nginx) + admin `unix:/run/mirrord-fetcher/admin.sock` (0600) | on-demand ("instant mirror") miss handler. No DB access; writes an event log (`<state_dir>/ondemand/events.log`). The admin listener (purge) requires `Authorization: Bearer` with the secret in `/etc/mirrord/fetcher-admin.secret` (0600, ≥ 16 bytes); the agent sends it only after `SO_PEERCRED` shows the socket is served by `fetch_user`. `/run/mirrord-fetcher` (tmpfiles, 2750 mirrord-fetch:nginx) is writable only by the fetch user, so no other local user can squat the listeners (a loopback TCP port could be taken during a restart; ip:port is still accepted, with a warning). Address and secret path are flags (`-admin-addr`, `-admin-secret-file`) on the fetcher and `Options` on the agent, not YAML. |
| `mirrord ctl …` | root | — | CLI client of the agent socket (`status`, `run <mirror>`, `stop`, `pause`, `resume`, `reload`, `purge`, `user-add`, …) |
| `mirrord site build` | root | — | one-shot public site build (the agent also runs it after each sync); in `shadow: true` it refuses the configured webroot unless `-webroot` points elsewhere or `-force` |
| `mirrord import-legacy --db old.db --out dir/` | any | — | converts the old SQLite DB to `mirrors.yaml` + `ondemand.yaml` |
| `mirrord check-config` | any | — | validates YAML (incl. `site.yaml`, rendered in memory against `mirrors.yaml`; a `site.data_file` under `/etc/mirrord` is looked up in `-dir`), prints the resolved argv of every mirror |
| `mirrord migrate plan\|shadow-report\|cutover-check` | root (read-only) | — | cut-over tooling from the old cron system (`internal/migrate`, §10); never writes, locks or creates anything |

Paths (all overridable by flags/env for tests): config dir `/etc/mirrord`, state `/var/lib/mirrord`
(`mirrord.db`, `logs/runs/YYYY/MM/DD/run-<id>.log`, `backups/`), runtime `/run/mirrord`.

## 2. Configuration as code

`/etc/mirrord/mirrord.yaml` (global) and `/etc/mirrord/mirrors.yaml` (mirrors) and
`/etc/mirrord/ondemand.yaml` (instant mirrors). Types live in `internal/config`.
The agent loads them at start and on `ctl reload`; an invalid file is rejected and the
previous valid config stays active. The DB never stores configuration, only runtime state,
except `mirror_state.paused` (operator toggle).

Rsync flags are **never free text**: a mirror chooses a `profile` (fixed argv sets compiled in
`internal/config/profiles.go`) and may set only typed options: `excludes` (pattern allow-list
regex `^[A-Za-z0-9._*?/~\[\]-]+$`), `bwlimit`, `timeout`, `delete` (one of the profile's
allowed delete modes). `source` must match `^rsync://[A-Za-z0-9.-]+(:[0-9]+)?/[A-Za-z0-9._/~+-]*$`
or `^https://` (https only for `kind: ondemand`). The final argv always ends with
`--stats`, the source and `<path>/`. **Every** rsync argv also gets `--safe-links` (when the
profile lacks it) and `--chmod=ug-s`, and `-a` is reduced to `-rlpt` (no owner/group/devices as
root): upstream content must never create escaping symlinks, setuid files or device nodes on the
host (ADR 0001 D6/D7). Volumes should be mounted `nosuid,nodev` (cutover-check warns).

Profiles (golden-tested against the old system's 22 tasks; a mismatch must be an explicit,
documented decision in `docs/adr/`):
- `rsync-archive`: `-rlptH --safe-links --delete-delay --delay-updates --timeout=<t>`
- `rsync-iso`: `-rlptH --safe-links --delete-after --timeout=<t>`
- `rsync-plain`: `-rlpt --delete --timeout=<t>`
- `script` (ubuntu archive/releases two-stage scripts): runs an allow-listed absolute script
  path under `/root` or `/etc/mirrord/scripts` with its own shebang, in a new process group,
  **with the same preflight as rsync**.
**Decision (ADR 0001):** five additional `legacy-rhel`, `legacy-cloudlinux`, `legacy-mariadb`,
`legacy-debian`, `legacy-arch` profiles reproduce the old cron flags byte-for-byte so the
migration changes no sync behaviour; moving a mirror to a clean profile is a later, per-mirror decision.
Agents implementing `internal/config/profiles.go` must derive the exact flag sets from the old
`seed.py` MATRIX + crontab import (`parse_crontab`) and the old `sync_tasks.flags_json`; if the
old flags are not recoverable from the repo, keep the sets above and list the gap in `docs/adr/0001-rsync-profiles.md`.

## 3. Database (SQLite, WAL, driver `github.com/ncruces/go-sqlite3`)

Schema in `internal/store/migrations/*.sql`, applied in order inside a transaction each,
tracked by `PRAGMA user_version`. Tables: `runs`, `run_events`, `mirror_state`,
`health_checks`, `volumes`, `volume_samples`, `notifications`, `users`, `sessions`,
`audit_log`, `ondemand_stats_hourly`, `ondemand_cache`, `kv`.
Retention (agent, daily 03:30 local): run logs 90 d, runs 2 y, health_checks 90 d,
volume_samples 30 d, notifications 90 d, audit_log 2 y, DB backup `VACUUM INTO` keep 14
(only files named `mirrord-YYYYMMDD.db` are rotated).

## 4. Agent internals

- **Queue**: `runs` rows with state `queued|running|success|no_change|failed|warn|interrupted|cancelled`.
  Partial unique index guarantees at most one `queued|running` run per mirror.
- **Scheduler** (`internal/scheduler`): 5-field cron via `robfig/cron/v3` parser
  (standard semantics incl. Sunday=0|7, ranges). On start and every 30 s: for each enabled,
  non-paused mirror compute next fire **from now**; missed fires collapse to one run if the miss
  is younger than `misfire_window` (default 30 m) else are skipped and logged. Retry: transient
  failures (rsync exit 5,10,12,23,30,35, timeout) retry with backoff `[15m,60m]` up to
  `max_attempts` (default 2). `shadow: true` (global) = compute and log decisions, insert runs
  with state `shadow`, never execute.
- **Limits** (`internal/lock`): in-process limiter keyed by volume (`max_per_volume`, default 1),
  upstream host (`max_per_upstream`, default 1), global (`max_global`, default 2); plus an OS
  `flock` file per mirror in `/run/mirrord/locks/<mirror>.lock` and, if configured,
  the mirror's `legacy_lock` path (real `flock(LOCK_EX|LOCK_NB)` on the old cron lock file so
  cron and mirrord can never overlap). Volume membership by exact path prefix with separator.
- **Preflight** (`internal/volume`): destination resolves under the mirror's volume mountpoint;
  the mountpoint is a real mount (`st_dev(mount) != st_dev(parent)`); the mounted filesystem UUID
  equals the configured `uuid` (from `/proc/self/mountinfo` + `/dev/disk/by-uuid`); free bytes
  ≥ `min_free`. Applies to every profile including `script`.
- **Runner** (`internal/runner`): `exec.Cmd` with `SysProcAttr{Setpgid:true}`, stdout+stderr
  streamed to the run log file (bounded line length, no full in-memory buffer); stop = SIGTERM to
  the process group, after 30 s SIGKILL; timeout same. Parses `--stats` (handles `-h`/human
  numbers and thousands separators). Outcome: exit 0 & transferred+deleted>0 → success; exit 0 &
  nothing changed → no_change; exit 24 → warn; signal/stop/timeout/boot change → interrupted;
  else failed. After success/no_change writes the trace file if configured (path excluded from
  `--delete` via an automatic `--exclude=/<trace>`).
- **Recovery**: on start, runs in `running` with a different boot id or dead pid become
  `interrupted`.
- **Health** (`internal/health`): per kind (`apt` InRelease/Release, `yum` repodata/repomd.xml,
  `pacman` *.db, `bsd`, `gentoo` metadata/timestamp*, `iso` checksum files, `generic` sentinel):
  read the local sentinel mtime/content, compare with upstream (`rsync --list-only <file>` or
  HTTPS HEAD Last-Modified, parsed in **UTC** — rsync is run with `TZ=UTC`). States:
  `healthy` (fresh), `lagging` (upstream newer, last success < max_age), `stale` (age > max_age
  or ≥3 consecutive failures), `broken` (volume/preflight failure), `unknown`. No
  "healthy_nochange" inflation: freshness is judged against upstream, not against "nothing
  changed".
- **Notifications** (`internal/notify`): events `run_failed`, `mirror_stale`, `mirror_recovered`,
  `volume_low`, `volume_unmounted`, `volume_recovered`, `fetcher_down`, `fetcher_recovered`; channels Telegram Bot API and SMTP (STARTTLS),
  configured in `mirrord.yaml` with secrets from files (`token_file`, `password_file`, mode 0600).
  Dedup key per (event, subject) with window; recovery always sent. **Decisions:** stale/broken is
  re-evaluated on every health check, so while the problem lasts it is re-sent once per
  `dedup_window` (a higher severity breaks through the dedup); paused mirrors get health recorded
  but are not notified; `run_failed` is sent only when no retry is planned. Each recovery event
  clears the dedup of what it recovers (`mirror_recovered`→`mirror_stale`,
  `volume_recovered`→`volume_unmounted`/`volume_low`, `fetcher_recovered`→`fetcher_down`) and is
  sent only while such an event is outstanding: `volume_recovered` when a sample is mounted, right
  UUID and below warn level again. **fetcher_down**: when instant mirrors are configured and not in
  shadow mode, the agent sends `HEAD /` to `nginx.fetcher_addr` every minute (any HTTP answer =
  alive, no proxy); after 3 consecutive failures it notifies `fetcher_down` (crit, subject
  `fetcher`, re-sent per dedup window), adds a `fetcher_down: …` warning to `/v1/status`, and on the
  next success logs the recovery and sends `fetcher_recovered`.
- **Agent API** (`internal/agentapi`): HTTP/1.1 over the unix socket, JSON. Server checks
  `SO_PEERCRED` uid ∈ {0, panel uid}. Endpoints: `GET /v1/status`, `POST /v1/mirrors/{id}/run|stop|pause|resume`,
  `POST /v1/reload`, `POST /v1/ondemand/{id}/purge` (`{"path":""}` = all), `POST /v1/users`, `POST /v1/users/{name}/password`,
  `POST /v1/sessions`, `DELETE /v1/sessions/{hash}`, `POST /v1/audit`, and for the panel
  `POST /v1/users/{name}/role|sessions/revoke|totp|totp/reset`, `POST /v1/notifications/read`
  — every mutating call carries `actor` and is audited by the agent.
  The panel never writes the DB itself. The socket and `mirrord.db` (+ `-wal`, `-shm`) are
  `root:mirrord-panel 0640/0660`; deploy/install.sh sets the group. Login rate limiting, lockout,
  TOTP replay protection and login audit entries live in the agent (`ValidateLogin`).
  A single-instance flock on `state_dir/mirrord.db.lock` guards the agent.

## 5. Panel (`internal/panel`)

`chi` router, `a-h/templ` views (generated `*_templ.go` committed), no htmx: one small vanilla
`web/static/app.js` (polling partials, confirm dialogs, EventSource live log; the panel works without
JS), plain CSS with tokens (no Node toolchain), OFL fonts (Vazirmatn, Inter) embedded via `web.Static`. Persian RTL default, English toggle; all strings in
`internal/panel/i18n/{fa,en}.json`. Pages: dashboard, mirrors list, mirror detail (runs history +
health), run detail (live log via SSE tailing the log file), queue & locks, volumes, instant mirrors
(list, detail, purge, cache browser bounded), notifications, users (admin), audit (admin), config
view (read-only YAML + validation result + reload button for admin).
Auth: Argon2id, TOTP (RFC 6238) required for admin (enrolment needs the single-use nonce the
agent issued at login; a password, role, session or TOTP change in between invalidates it), sessions server-side (token sha256 in DB via
agent), cookie `Secure; HttpOnly; SameSite=Strict`, CSRF token per session, idle timeout 30 m,
absolute 12 h, sessions revoked on password change, login rate limit in the agent (shared),
`next` redirect only to same-origin paths starting with `/` and not `//` or `/\`.
Roles viewer < operator < admin; controls not allowed to a role are not rendered.
Security headers: CSP without `unsafe-inline` (no inline JS/CSS), `frame-ancestors 'none'`.

## 6. Instant mirror ("میرور لحظه‌ای") — behaviour MUST match the old system

Source of truth for behaviour: old `app/mirrormgr/ondemand/{fetcher,config_gen,paths,stats,ops}.py`
and `docs/ON_DEMAND_MIRROR_*.md`. Summary:
- nginx vhost per instant mirror (generated by the agent into `/etc/nginx/mirrord/ondemand-<id>.conf`,
  validated with `nginx -t`, reloaded, rolled back on failure).
- `ttl: 0` (classic): `location / { try_files $uri @miss; }`; first request for a file misses,
  `@miss` (internal) proxies to the fetcher with header `X-OD-Mirror: <id>`; the fetcher downloads
  from the origin, stores the complete file under `<root>/<path>` and answers with
  `X-Accel-Redirect: /__od-static/<id>/<path>`; every later request is served by nginx from disk
  and never reaches Go.
- `ttl > 0`: all of `location /` goes to the fetcher which decides freshness: fresh → accel;
  stale → conditional GET with the origin's own Last-Modified/ETag (stored in `user.mirrord.*`
  xattrs; file mtime only as fallback); 304 → touch mtime; 200 → atomic replace; network/DNS
  error or origin 5xx within `ttl + stale_grace` → serve stale copy (4xx and blocked redirects
  are never hidden by a stale copy; unreachable origin on a miss → 504, as the old system).
- `enabled: false` keeps the vhost: cached files are still served, misses answer 404
  (old "disable blocks only misses"); only deleting the mirror removes the vhost.
- The agent tells the fetcher to re-read its config (`POST /admin/reload` on the admin listener)
  whenever a reload changes ondemand.yaml; SIGHUP does the same by hand. The fetcher answers 503
  while a root's volume is not mounted (mount + UUID check of `internal/volume`).
- Single-flight per path (concurrent misses of one file cause one origin fetch). HEAD on miss is
  forwarded without storing. Range on miss → full file stored, nginx answers 206.
- Origin errors never create files; 404/403 negative cache 60 s.
- Limits: per-mirror `max_concurrent`, `max_file_mb` (413), `max_cache_mb` budget (507),
  parallel ranged download when `Accept-Ranges` and size ≥ `parallel_min_mb` with
  `fetch_connections` segments.
- Storage: temp file `.od-tmp-*` in the same directory, fsync, rename. nginx denies `\.od-tmp-`.
  At start the fetcher removes leftover `.od-tmp-*` files older than 1 h from every root in the
  background (bounded walk, symlinks never followed; `Options.TempMaxAge`).
- Logging: global `log_format od_hitmiss` (http context, file `<conf_dir>/00-od-logformat.conf` so it
  is read before the vhosts); hit/miss = `$upstream_addr` empty or not. In `shadow: true` the agent
  generates no nginx, rsyncd or site files (the old system still owns them).
  The agent ingests access logs + fetcher event log incrementally (inode/offset cursor) into
  `ondemand_stats_hourly` and scans cache size into `ondemand_cache`.
- Purge: agent-side (`ctl purge` / panel), per path with the same single-flight lock (via the
  fetcher's admin socket with a shared secret, peer uid checked) or whole mirror.

**Known bugs of the old fetcher that must NOT be reproduced** (each needs a test):
truncated download stored as complete (verify byte count == Content-Length and segment
Content-Range); running as root; one lock file per random path in /run (use in-memory
single-flight keyed map); DNS rebinding / redirect SSRF (check the resolved IP in the dialer's
`Control` hook and on every redirect hop via `CheckRedirect`, private/loopback/link-local/CGNAT
denied unless `allow_private_origin`); DNS failure in ttl mode must still serve stale; chunked
responses must count against the cache budget while streaming; mixed segments if the origin file
changes (use `If-Range` with ETag/Last-Modified); HEAD path must use the same path validation and
redirect checks; non-ASCII paths percent-encoded correctly; `proxy_read_timeout` configurable
(default 3600 s) so long first downloads do not 504.

## 7. Public site (`internal/site`)

Static HTML generated with Go `html/template` into the webroot (`/mnt/mirror.hostbaran.com`):
`/index.html`; per-mirror pages at `/about/<mirror>/index.html` (mirror paths such as `/ubuntu/`
are the data directories themselves and are never written); `/status/index.html`, `/status.json`,
`/mirrors.json` (backwards compatible shape with the old file: `generated`, `rsync_base`,
`https_base`, `live{id:{name,size_bytes,size_files,last_success,health,status}}`), `robots.txt`,
`sitemap.xml`, `setup.sh` + `setup.sh.minisig` (signature step is optional, key path in config).
Content (descriptions, setup snippets per distro version, categories, logos) comes from
`/etc/mirrord/site.yaml` (converted from the old `etc/site-data.json`). All writes are atomic
(temp + rename); never deletes or touches mirror directories/symlinks. Works without JS; a tiny
JS file only adds search filtering and copy buttons. Light/dark via `prefers-color-scheme`.
Setup snippets must fix the old bugs: Linux Mint keeps `-updates/-security/-backports`, Ubuntu
arm64 points at `ubuntu-ports` (or is not offered if not mirrored).

Also generated by the agent: `/etc/rsyncd.d/mirrord.conf` (one read-only module per mirror with
`publish.rsync_module: true`); every value validated (no newlines, safe charset) and the file written
atomically, then `rsyncd` HUP only if content changed.

## 8. Layout

```
cmd/mirrord/            main + subcommands
internal/config         YAML types, defaults, validation, profiles, argv builder
internal/store          DB open, migrations, typed queries
internal/legacy         import from the old Python DB
internal/lock           limiter + flock
internal/volume         mount identity, statfs, preflight
internal/runner         exec, process group, stats parsing, outcome
internal/scheduler      cron, misfire, retry, shadow
internal/agent          daemon wiring: queue loop, recovery, retention, periodic jobs
internal/agentapi       unix-socket server + client
internal/health         checkers + state machine
internal/notify         telegram, smtp, dedup
internal/panel          http handlers, auth, templ views, i18n
internal/ondemand       fetcher, nginx conf generation, purge, stats ingest
internal/site           public site + mirrors.json/status.json + rsyncd.conf
web/static              css, small js, fonts (embedded by package web)
deploy/                 systemd units, nginx samples, install.sh, sysusers
docs/                   ARCHITECTURE.md (this), RUNBOOK.md, MIGRATION.md, adr/
test/e2e                end-to-end tests: built binary + private nginx + in-process agent
```

## 9. Engineering rules

- Go ≥ 1.24, `go vet` and `go test ./...` clean; tests never touch real `/mnt*`, `/etc`, `/run`,
  real DB or network (use `t.TempDir()`, `httptest`, fake rsync scripts on PATH).
- Build on this dev host with `source scripts/dev-env.sh` (limits parallelism: production
  server shares the machine). Never run `mirrord agent` as root here.
- No `os/exec` with a shell. No string-built config files without validated values.
- Errors wrapped with context; `log/slog` JSON logs.
- Every package has a `doc.go` summary and table-driven tests for its edge cases.

## 10. Migration tooling (`mirrord migrate`, `internal/migrate`)

All three commands only read: the old DB with SQLite `mode=ro`, mirrord.db read-only, crontab and
cron logs as plain files. Exit status 0 = nothing wrong, 1 = differences/failures, 2 = usage/input error.

- `migrate plan -dir /etc/mirrord [-old-db old.db] [-crontab saved-crontab] [-cron-tz ZONE]`: pairs
  each mirror with the old crontab line and old DB task that sync the same directory (scripts: the
  same script path; else the import-legacy id) and prints old vs new schedule, argv, lock, trace,
  path and enabled state. The crontab (what really runs) is parsed like the old
  `seed.parse_crontab`; the old argv is rebuilt like the old `build_argv` (golden-tested against the
  Python output). Expected differences: D1–D5 of ADR 0001, S1 (every fire shifted by the same
  < 60 min: the old docs/04-migration.md stagger), O1 (`--bwlimit` order). Anything else —
  other flags, other fires, a cron flock that is not the mirror's `legacy_lock`, another trace,
  old lines/tasks without a mirror, cron and a live mirrord running the same mirror without a
  shared flock — is UNEXPECTED. Schedules are compared by their fires over a year, with cron
  evaluated in `-cron-tz` (default UTC).
- `migrate shadow-report [-db mirrord.db] [-old-db old.db] [-cron-log FILE]… [-since 168h|-from T] [-to T] [-tolerance 1h]`:
  pairs the agent's shadow decisions (runs with trigger `shadow` requested by the scheduler)
  with the old system's scheduled runs (old `jobs` with trigger `schedule`, not dry-run; cron log
  `CMD (…)` lines, RFC 3339 or classic syslog timestamps) per mirror, nearest first within the
  tolerance, and reports missed (old ran, mirrord would not) and extra runs. Unpaired entries
  within the tolerance of the window edges are ignored. Mirrors disabled in mirrors.yaml cannot be
  predicted (the scheduler skips them) and are listed, not counted.
- `migrate cutover-check [-state-dir D] [-crontab FILE|none]… [-fetcher-secret F]`: PASS/WARN/FAIL
  table: config valid; each volume mounted with the configured UUID (no UUID = WARN); each
  `legacy_lock` present (missing = WARN, mirrord creates it); each script executable with a `#!`;
  every directory under each instant-mirror root writable by `fetch_user` (bounded walk, no
  symlinks); `fetcher-admin.secret` 0600, ≥ 16 bytes, owned by `fetch_user`; `mirrord.db` (+wal/shm)
  in `panel_user`'s primary group, 0640; notification and signing secrets 0600; active crontab
  sync lines (WARN; FAIL when the mirror runs live in mirrord without the same flock).
