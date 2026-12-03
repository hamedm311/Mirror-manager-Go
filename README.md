# mirrord

mirrord manages the HostBaran public mirror (mirror.hostbaran.com). It
replaces the old Python "mirror-manager" (`/opt/mirror-manager`) and the root
crontab that ran before it. It is a single static Go binary.

- **Synced mirrors.** It runs rsync (or an allow-listed two-stage script) on a
  cron schedule. Before a sync it checks the volume, and it takes per-volume,
  per-upstream and global locks plus the old cron flock files.
- **Instant mirrors** ("میرور لحظه‌ای"). This is an nginx pull-through cache:
  nginx serves files from disk, and a miss goes to an unprivileged fetcher
  that downloads the file once.
- **Health and alerts.** It compares each mirror's freshness with upstream and
  watches volumes. It sends alerts by Telegram and e-mail.
- **Public site.** It generates the static public site (`index.html`,
  `/status/`, `mirrors.json`, `setup.sh`) and the rsyncd module file.
- **Admin panel.** The panel has roles, TOTP for admins and an audit log.

## Quick install on the production server (Ubuntu 24.04)

One command, as root on the mirror host. It downloads the latest release
bundle, checks its sha256, unpacks it into `/root/mirrord/current` and runs
`deploy/setup-production.sh` (phases 0–1 of [docs/MIGRATION.md](docs/MIGRATION.md):
checks, backup, install, configure, plan, start in **shadow** mode). It asks
before every step and never touches the old system.

While the repository is **private**, give a GitHub token with read access
(it is read without echo, so it stays out of the shell history):

```sh
read -rsp 'GitHub token: ' GH_TOKEN && echo && export GH_TOKEN
curl -fsSL -H "Authorization: Bearer $GH_TOKEN" \
  https://raw.githubusercontent.com/hamedm311/Mirror-manager-Go/main/get.sh | sudo -E bash -s -- all
```

If the repository is made public, no token is needed:

```sh
curl -fsSL https://raw.githubusercontent.com/hamedm311/Mirror-manager-Go/main/get.sh | sudo bash -s -- all
```

Other steps use the same command with another argument, or run the unpacked
script directly:

```sh
sudo /root/mirrord/current/deploy/setup-production.sh preflight     # read-only checks only
sudo /root/mirrord/current/deploy/setup-production.sh panel --domain <panel host> --allow <VPN CIDR>
sudo /root/mirrord/current/deploy/setup-production.sh report --since 7d   # after 7 days in shadow
sudo /root/mirrord/current/deploy/setup-production.sh help
```

`MIRRORD_VERSION=v0.1.0` pins a release (default: latest). Phase 2 and later
(going live) are manual: [docs/MIGRATION.md](docs/MIGRATION.md).

**Publishing a release** (maintainers): `VERSION=vX.Y.Z scripts/make-bundle.sh`,
then attach `dist/mirrord-vX.Y.Z-linux-amd64.tar.gz` and its `.sha256` to a
GitHub release with tag `vX.Y.Z`.

## Architecture in ten lines

```
mirrord agent    root. Scheduler, sync runner, locks, volume preflight, health, notifications,
                 site build, nginx/rsyncd file generation. The ONLY writer of the SQLite DB.
                 API: HTTP over /run/mirrord/agent.sock (uid 0 and the panel uid only).
mirrord panel    user mirrord-panel. Admin UI on /run/mirrord-panel/panel.sock behind nginx.
                 Reads the DB read-only; every change is a call to the agent socket.
mirrord fetcher  user mirrord-fetch. Instant-mirror miss handler on /run/mirrord-fetcher/fetch.sock (admin: admin.sock).
                 No DB access; writes cache files and <state_dir>/ondemand/events.log.
mirrord ctl      root CLI for the agent socket (status, run, stop, pause, reload, purge, users).
Config as code:  /etc/mirrord/{mirrord,mirrors,ondemand,site}.yaml. The DB holds runtime state only.
State:           /var/lib/mirrord (mirrord.db, run logs, daily DB backups).
```

The binding design contract is [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md).
Decisions that depart from it are recorded in [docs/adr/](docs/adr/).

## Building

Requirements:

- Go **1.27.4** or newer, the version in `go.mod`.
- No CGO. The SQLite driver (`ncruces/go-sqlite3`) is pure Go/wasm, so the
  binary is fully static.

```sh
CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.version=$(git describe --always --dirty 2>/dev/null || echo dev)" \
    -o bin/mirrord ./cmd/mirrord
./bin/mirrord version
```

The web assets (`web/static`: CSS, JS, fonts) and the i18n files are embedded
in the binary, so there is no Node toolchain and no separate asset install.

**templ.** The panel views are `a-h/templ` templates
(`internal/panel/*.templ`). The generated `*_templ.go` files are committed
next to them, so a normal build does **not** need the templ CLI. If you edit a
`.templ` file, regenerate with the same templ version as `go.mod`
(v0.3.1118) and commit the result:

```sh
go run github.com/a-h/templ/cmd/templ@v0.3.1118 generate -path internal/panel
```

**Tests.**

```sh
go vet ./...
go test -count=1 ./...
```

- The tests never touch the real `/etc`, `/run`, `/var`, `/mnt*`, any real
  DB or the internet.
- `test/e2e` builds the binary and starts a private nginx on high loopback
  ports. It is skipped when `/usr/sbin/nginx` is missing or when
  `MIRRORD_NO_NGINX=1` is set.
- `deploy/deploy_test.go` checks the systemd units, sysusers.d and tmpfiles.d
  files against the flags and defaults in the code.
- On the shared development host, run `source scripts/dev-env.sh` first. It
  limits parallelism and lowers priority. Run build, vet and test one after
  the other, never in parallel.

## Installing

**Production host (Ubuntu 24.04), replacing the old system:** build the
bundle with `scripts/make-bundle.sh`, copy `dist/mirrord-<version>-linux-amd64.tar.gz`
to the host, unpack it and run `sudo deploy/setup-production.sh all`
(phases 0–1 of [docs/MIGRATION.md](docs/MIGRATION.md); `help` lists every step).

`deploy/install.sh` installs a **prebuilt** binary. It never builds anything.
It is idempotent and never overwrites an existing config:

```sh
sudo deploy/install.sh --binary bin/mirrord            # install, enable nothing
sudo deploy/install.sh --binary bin/mirrord --dry-run  # show what it would do
```

`--destdir DIR` stages the files into a directory (for packaging or review).
`--enable` validates the config and then starts the three services. For a
first install that replaces the old system, follow
[docs/MIGRATION.md](docs/MIGRATION.md) instead of using `--enable`.

## Repository layout

```
cmd/mirrord/           main + subcommands (agent, panel, fetcher, ctl, site, check-config,
                       import-legacy, migrate, version)
internal/config        YAML types, defaults, validation, rsync profiles, argv builder
internal/store         SQLite open, schema migrations, typed queries, retention, backup
internal/legacy        read-only import from the old Python DB and crontab
internal/migrate       cut-over tooling (migrate plan / shadow-report / cutover-check)
internal/lock          in-process limiter + flock files (incl. legacy cron locks)
internal/volume        mount identity (UUID), statfs, preflight
internal/runner        exec in a process group, rsync --stats parsing, outcome
internal/scheduler     cron evaluation, misfire window, retry, shadow mode
internal/agent         the daemon: queue, workers, recovery, monitoring, publishing, maintenance
internal/agentapi      unix-socket HTTP API server and client
internal/health        freshness checkers and the health state machine
internal/notify        Telegram + SMTP channels, dedup, recovery events
internal/panel         admin UI: handlers, auth (Argon2id, TOTP), templ views, i18n (fa/en)
internal/ondemand      instant mirrors: fetcher, nginx vhost generation, stats ingest
internal/site          public site, mirrors.json/status.json, setup.sh, rsyncd module file
web/                   embedded static assets (CSS, JS, fonts)
deploy/                systemd units, sysusers.d, tmpfiles.d, logrotate, nginx samples,
                       install.sh, example YAML (deploy/examples)
docs/                  ARCHITECTURE.md, RUNBOOK.md, MIGRATION.md, adr/
test/e2e               end-to-end tests (built binary + private nginx)
scripts/dev-env.sh     toolchain settings for the shared development host
```

## Documentation

| Document | For |
|---|---|
| [docs/RUNBOOK.md](docs/RUNBOOK.md) | Daily operation: services, `mirrord ctl`, editing mirrors, logs, alerts, backups, upgrades, users, common failures. |
| [docs/MIGRATION.md](docs/MIGRATION.md) | Step-by-step cut-over from the old mirror-manager and cron, with rollback at every step. |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | The design contract every package is built against. |
| [docs/adr/0001-rsync-profiles.md](docs/adr/0001-rsync-profiles.md) | rsync profiles and the intended argv differences from the old 22 tasks. |
| [docs/adr/0002-site-content.md](docs/adr/0002-site-content.md) | Public site content (`site.yaml`) and its fixes. |
| `deploy/examples/*.yaml` | Annotated example configuration (every key, with its default). |
