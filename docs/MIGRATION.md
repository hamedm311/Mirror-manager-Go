# Migrating from the old mirror-manager to mirrord

This is the cut-over procedure from the old Python system to mirrord. The old
system is `/opt/mirror-manager`, with the services `mirrormgr-web`,
`mirrormgr-scheduler`, `mirrormgr-worker` and `mirrormgr-ondemand`, and the
root crontab that came before it.

**The rule:** the mirror keeps serving during the whole migration. Every step
says how to undo it. Nothing in the old system is deleted until the final
clean-up, 30 days after the end.

- Daily operation afterwards: [RUNBOOK.md](RUNBOOK.md).
- Design: [ARCHITECTURE.md](ARCHITECTURE.md).
- The intended argv differences: [ADR 0001](adr/0001-rsync-profiles.md).

## Guided script for phases 0 and 1

`deploy/setup-production.sh` automates phase 0 and phase 1 on the Ubuntu
host from the release bundle (`scripts/make-bundle.sh` builds
`dist/mirrord-<version>-linux-amd64.tar.gz`: `bin/mirrord`, `deploy/`,
`docs/`). Each subcommand is one step below and can be rerun:

```sh
tar -xzf mirrord-<version>-linux-amd64.tar.gz -C /root && cd /root/mirrord-<version>-linux-amd64
sha256sum -c SHA256SUMS
sudo deploy/setup-production.sh preflight      # read-only checks (0.1)
sudo deploy/setup-production.sh all            # backup, install, configure, plan, shadow (0.2–1.1); asks before each
sudo deploy/setup-production.sh panel --domain <panel host> --allow <VPN CIDR>[,<CIDR>]
sudo deploy/setup-production.sh report --since 7d   # after the window (1.3, 1.4)
sudo deploy/setup-production.sh debian-trace        # debian's own project/trace/mirror.hostbaran.com (as in the cron days)
```

`plan` fails only on the comparison with the **current** old system (its
crontab and DB). The comparison with the pre-manager crontab backup is
written to `plan-pre-manager-*.txt` for reference: it shows changes the old
manager made since, not mirrord differences.

It never touches the old services, cron, the webroot, the volumes or the
caches, opens the old DB read-only, and never turns shadow mode off. Phase 2
and later stay manual, as described below.

## Overview

| Phase | What changes for users | Rollback |
|---|---|---|
| 0. Confirm, back up, build, install, configure, `migrate plan` | nothing | uninstall |
| 1. Shadow: mirrord computes decisions beside the old system for N days; `shadow-report`, `cutover-check` | nothing | stop mirrord |
| 2. Synced mirrors, batch by batch | nothing visible if it goes well | per mirror: disable in mirrors.yaml, re-enable in the old system |
| 3. Retire the old scheduler/worker; switch the public site and rsyncd | new public site | restore vhost, rsyncd.conf and site files; start the old services |
| 4. Instant mirrors (all at once) | none: both fetchers run while nginx switches | restore old vhosts, start `mirrormgr-ondemand` |
| 5. Panel; retire `mirrormgr-web` | new admin URL | start `mirrormgr-web` |
| 6. Clean-up after 30 days | none | — |

### Why instant mirrors come last

1. **They cannot be piloted or shadowed.** Both systems define the global
   nginx `log_format od_hitmiss`, and the old vhosts name the old fetcher's
   mirror names. So the nginx side switches all at once. (The fetchers
   themselves can run side by side: the old one listens on
   `127.0.0.1:8301`, mirrord's on `unix:/run/mirrord-fetcher/fetch.sock`.)
   `shadow-report` covers scheduled syncs only. Synced mirrors, in contrast,
   move one at a time and are checked for days in shadow mode first.
2. **The agent writes no instant-mirror vhosts in shadow mode.** The switch
   needs `shadow: false`, which happens only in phase 2. Doing them after
   phase 2 also means the agent, `ctl`, the alerts and the logs have already
   run live for a while, before the change users see on every request.
3. **They are independent and cheap to roll back.** They use separate
   processes, vhosts and storage roots. The old root-run fetcher can still
   write into trees that are now owned by `mirrord-fetch`. So putting them
   last costs nothing, and undoing them is quick: three file moves and one
   service start.

A synced-mirror failure shows up as staleness hours later and is retried
automatically. An instant-mirror failure is a 5xx on the next miss. The
riskier switch therefore goes last.

## Phase 0 — preparation (no service changes)

### 0.1 Owner confirmation items

Answer these **before** phase 2. Record the answers in the change ticket.

1. **Who runs the syncs today?** The old status document (Nov 2026) says that
   all cron sync lines are commented out and that the old
   `mirrormgr-scheduler` and `mirrormgr-worker` run the 22 tasks. Check:

   ```sh
   crontab -l -u root | grep -v '^[[:space:]]*#' | grep -e rsync -e archive.sh -e releases.sh
   systemctl is-active mirrormgr-scheduler mirrormgr-worker mirrormgr-ondemand mirrormgr-web
   ```

   Both paths are handled below. Note an important difference:
   - **The old worker does NOT really lock `legacy_lock`.** Its "legacy lock"
     is a directory in its own lock dir, not a `flock` on
     `/var/run/*_rsync.lock`.
   - So `legacy_lock` keeps **cron** and mirrord apart, but **never** the old
     worker and mirrord.
   - A mirror must therefore be disabled in the old system *before* it is
     enabled live in mirrord.
2. **Exact flags of the 10 reconstructed tasks.** The real crontab backup is
   not in the repo. These 10 lines were rebuilt from the old docs (`[docs]`
   in `internal/config/testdata/legacy_crontab.txt`), not copied:
   - cloudlinux-swng
   - plesk-linux
   - plesk-win
   - debian-cd
   - linuxmint
   - linuxmint-iso
   - raspbian
   - gentoo
   - gentoo-portage
   - kali-images

   Step 0.6 compares them with the real crontab backup and the old DB. If
   their flags differ, the `legacy-*` profile golden test must be regenerated
   from the real crontab (ADR 0001). That is a code change, not a YAML tweak.
3. **FreeBSD source form.** The old test fixture has
   `rsync://ftp.se.freebsd.org::FreeBSD`, which rsync cannot parse.
   INVENTORY.md has `ftp.se.freebsd.org::FreeBSD`. mirrord uses
   `rsync://ftp.se.freebsd.org/FreeBSD` (D3).
   - Confirm which form the live crontab or old task really uses.
   - Confirm that upstream answers:

     ```sh
     rsync --list-only rsync://ftp.se.freebsd.org/FreeBSD/ | head
     ```

4. **`/root/archive.sh` and `/root/releases.sh`.** mirrord executes them
   directly instead of `/bin/sh script` (D5). Each script:
   - must be executable;
   - must start with a shebang (`#!/bin/sh` if it relies on being run by sh);
   - must remove its own `Archive-Update-in-Progress-ubuntu.hostbaran.com`
     marker, which the old adapter used to delete.

   Fix them as follows:

   ```sh
   head -1 /root/archive.sh /root/releases.sh; ls -l /root/archive.sh /root/releases.sh
   cp -a /root/archive.sh /root/archive.sh.pre-mirrord; cp -a /root/releases.sh /root/releases.sh.pre-mirrord
   chmod 0700 /root/archive.sh /root/releases.sh      # and add "#!/bin/sh" as line 1 if missing
   ```

   Also check whether they write anything under `/root` (lock, state or log
   files). If they do not, remove `ReadWritePaths=-/root` from
   `mirrord-agent.service` later.
5. **Volume UUIDs.** The UUID check is the strongest guard against syncing
   onto an unmounted volume. The example has empty UUIDs. Get them:

   ```sh
   for m in /mnt /mnt2 /mnt3; do printf '%s %s\n' "$m" "$(findmnt -no UUID "$m")"; done
   ```

6. **Distribution family.** Production is **Ubuntu** (confirmed by the
   owner). `install.sh` reads `/etc/os-release` and uses the nginx worker
   group `www-data` there (and `nginx` on RHEL-family hosts); check the
   `nginx worker group:` line it prints. The host is Ubuntu 24.04
   (systemd 255), which supports every directive in the units (they need
   systemd >= 248).
7. **Time zone of the host** (cron uses it): `timedatectl show -p Timezone --value`.
   This value is `ZONE` in the `-cron-tz` flags below. mirrord schedules are
   always UTC.

### 0.2 Back up the old system

Rollback point for everything. Nothing here changes the system.

```sh
B=/root/mirrord-cutover/backup-$(date +%Y%m%d); mkdir -p "$B"
crontab -l -u root > "$B/crontab.root"
cp -a /root/archive.sh /root/releases.sh "$B/"
nginx -T > "$B/nginx-T.txt" 2>&1
tar -C / -czf "$B/etc-nginx.tgz" etc/nginx
cp -a /etc/rsyncd.conf "$B/" 2>/dev/null
cp -a /opt/mirror-manager/var/db/mirror-manager.db* "$B/"     # see note below
ls -la /mnt/mirror.hostbaran.com > "$B/webroot-listing.txt"
sha256sum "$B"/* > "$B/SHA256SUMS" 2>/dev/null
```

Note on the old DB:

- A `cp` of a live SQLite DB can be inconsistent. Prefer the old system's own
  backup in `/opt/mirror-manager/backups/`, or stop `mirrormgr-scheduler`
  and `mirrormgr-worker` for the copy.
- The `migrate` and `import-legacy` commands below read the **live** DB
  safely: they open it with SQLite `mode=ro`.

### 0.3 Build

On a build machine, not necessarily the mirror host. See README.md.

```sh
CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$(git describe --always --dirty 2>/dev/null || echo dev)" -o bin/mirrord ./cmd/mirrord
go test -count=1 ./...
```

Copy `bin/mirrord` and the `deploy/` directory to the host, for example the
whole checkout to `/root/mirrord-src`.

Rollback: none needed.

### 0.4 Install (nothing enabled or started)

```sh
cd /root/mirrord-src
deploy/install.sh --binary bin/mirrord --dry-run            # review every change
deploy/install.sh --binary bin/mirrord                      # nginx group detected (www-data on Ubuntu)
```

What this installs:

- the binary, the units, sysusers, tmpfiles and logrotate;
- the users `mirrord-panel` and `mirrord-fetch` and the group `mirrord`;
- the directories;
- `/etc/mirrord/mirrord.yaml` and `site.yaml` from the examples, **in shadow
  mode**;
- `/etc/mirrord/fetcher-admin.secret`.

It **never** does the following:

- edit `/etc/nginx/conf.d`, cron, the webroot or the volumes;
- create `mirrors.yaml` or `ondemand.yaml`;
- start anything without `--enable`. **Do not use `--enable` here.**

The new unit names (`mirrord-*`) do not collide with the old `mirrormgr-*`
ones.

**Rollback:** the uninstall procedure in the header of `install.sh` (or
`install.sh --help`). It keeps all data.

### 0.5 Configure and import

**`/etc/mirrord/mirrord.yaml`:**

- Keep `shadow: true`.
- Fill each volume's `uuid` (0.1 item 5).
- Check `site_url`, `rsync_url` and `webroot`.
- Set `rsyncd.enabled: false` for now. It is switched on in phase 3.
- Optionally add `notify:` now (RUNBOOK §9). Health checks are real even in
  shadow mode, so stale mirrors are alerted. That is a good test of the
  channels, but may duplicate the old system's alerts.

**Import the old configuration:**

```sh
mirrord import-legacy -db /opt/mirror-manager/var/db/mirror-manager.db -out /root/mirrord-import
```

It writes `mirrors.yaml` and `ondemand.yaml`, prints a `volumes:` block taken
from the old `storage_locations`, and prints **warnings**. Read every warning:

- An unknown flag set becomes `rsync-archive` with `enabled: false`, so it is
  never changed silently.
- Renamed instant-mirror ids are reported.
- Old nginx site files are reported, to be removed after the cut-over.
- Ignored certificate paths are reported.
- **Missed fires after an outage.** The old scheduler's default
  `misfire_policy: run_once` ran a missed fire once on restart, however
  late. mirrord runs a missed fire only if it is younger than
  `limits.misfire_window` (default 30m) and otherwise logs
  `schedule missed` and waits for the next fire, so after a 45-minute
  outage across 00:07 debian waits until 12:07. To keep the old catch-up,
  set `limits.misfire_window` in mirrord.yaml to the longest schedule
  period (e.g. `12h`). The importer warns about this once.
  `stagger_sec` of the old schedules is ignored: the old scheduler never
  applied it either, so the old cron expressions are the real fire times.

**Review the generated YAML** against the curated example, which holds the 22
tasks with the ADR 0001 profiles, staggered schedules, legacy locks, traces
and health kinds:

```sh
diff -u /root/mirrord-src/deploy/examples/mirrors.yaml /root/mirrord-import/mirrors.yaml | less
```

Pick one source, usually the import corrected with what the example documents,
and install it:

```sh
install -m 0640 -o root -g mirrord /root/mirrord-import/mirrors.yaml /etc/mirrord/
# ondemand.yaml is NOT installed yet: instant mirrors are phase 4.
mirrord check-config
```

Read the argv that `check-config` prints for every mirror.

**Rollback:** remove the files in `/etc/mirrord`. Nothing runs yet.

### 0.6 `migrate plan`

This compares the old crontab and the old DB with `mirrors.yaml`: schedule,
argv, lock, trace, path and enabled state.

```sh
mirrord migrate plan -old-db /opt/mirror-manager/var/db/mirror-manager.db \
    -crontab /root/mirrord-cutover/backup-*/crontab.root -cron-tz ZONE
# also against the pre-manager crontab backup, which still has the active cron lines:
ls /opt/mirror-manager/backups/crontab.root.*
mirrord migrate plan -crontab /opt/mirror-manager/backups/crontab.root.<date> -cron-tz ZONE
```

Exit codes: 0 = no UNEXPECTED rows; 1 = something UNEXPECTED; 2 = input
error.

- **Expected:** D1–D5 (ADR 0001); S1 (every fire shifted by the same amount,
  under 60 min: the old stagger); O1 (`--bwlimit` order).
- **UNEXPECTED:** anything else. Fix `mirrors.yaml`, or get an explicit owner
  decision, until the plan shows `0 UNEXPECTED`. Typical UNEXPECTED rows:
  - other flags;
  - other fire times;
  - a cron flock that is not the mirror's `legacy_lock`;
  - another trace file;
  - old lines or tasks with no mirror.
- **NOTE rows** are information. For example, the `debian-security` cron
  line does not take `/var/run/debsec_rsync.lock`, so that lock does not keep
  cron and mirrord apart for it.

Against the reconstructed crontab in the repo, the plan shows 22 rows, 0
UNEXPECTED. The real crontab is what counts (item 2 of 0.1).

## Phase 1 — shadow mode

### 1.1 Start the agent and panel in shadow mode

In `/etc/mirrord/mirrors.yaml`, set `enabled: true` on every mirror the old
system runs. The scheduler ignores disabled mirrors even in shadow mode, so a
disabled mirror produces nothing to compare. With `shadow: true`, the agent:

- **executes nothing**;
- writes no nginx, rsyncd or site files;
- records each scheduling decision as a `shadow` run;
- still runs health checks and volume samples, which are read-only.

```sh
mirrord check-config && grep -n '^shadow: true' /etc/mirrord/mirrord.yaml
systemctl enable --now mirrord-agent
mirrord ctl status            # must say: mode SHADOW (nothing is executed)
```

**Do not start `mirrord-fetcher` yet.** It is started in phase 4.2, once
`ondemand.yaml` is installed. (It listens on
`unix:/run/mirrord-fetcher/fetch.sock`, so it does not collide with
`mirrormgr-ondemand` on `127.0.0.1:8301`. Do not set `nginx.fetcher_addr`
to `127.0.0.1:8301`: a loopback TCP port can be taken by any local user.)

**Panel.**

1. Copy `/usr/local/share/mirrord/nginx/mirrord-panel.conf` to
   `/etc/nginx/conf.d/`.
2. Edit the server name, the certificate and the **allow-list**. During the
   migration, use a host name other than the old panel's
   (`mirror-manager.hostbaran.com`), or the VPN address.
3. Start the panel and create the first admin:

   ```sh
   nginx -t && systemctl reload nginx
   systemctl enable --now mirrord-panel
   mirrord ctl user-add admin -role admin     # prints a one-time password; TOTP enrolment at first login
   ```

**Rollback:**

```sh
systemctl disable --now mirrord-panel mirrord-agent
rm /etc/nginx/conf.d/mirrord-panel.conf
nginx -t && systemctl reload nginx
```

The old system was never touched.

### 1.2 Run in shadow for N days

**N ≥ 7.** The least frequent schedules fire twice a day, so 7 days gives at
least 14 comparable fires per mirror and covers a full week. Use 14 days if
the shadow report shows anything you cannot explain.

During the window:

- Watch `mirrord ctl status` and the panel. Health states should match
  reality: compare with the old panel. Volume states and UUIDs must be `ok`.
- Make no changes to the old system's schedules. If you must make one, make
  the same change in mirrors.yaml so that the comparison stays meaningful.

### 1.3 `migrate shadow-report`

This pairs every shadow decision with what the old system really ran:

- old DB `jobs` with trigger `schedule`, excluding dry runs;
- cron log `CMD (…)` lines.

```sh
# old manager runs the syncs:
mirrord migrate shadow-report -old-db /opt/mirror-manager/var/db/mirror-manager.db -since 168h
# cron runs (some of) them: give the cron log too (repeatable)
#   RHEL:   -cron-log /var/log/cron -cron-log /var/log/cron-<date>
#   Debian: journalctl -u cron --since "-8 days" -o short > /root/mirrord-cutover/cron.log
mirrord migrate shadow-report -old-db /opt/mirror-manager/var/db/mirror-manager.db \
    -cron-log /root/mirrord-cutover/cron.log -cron-tz ZONE -since 168h
```

Note: `-since` and `-tolerance` take a Go duration or whole days/years
(`7d` = `168h`), like the durations in mirrord.yaml. Use `-from`/`-to` (RFC 3339) for an exact window. `-tolerance`
defaults to `1h`.

How to read it:

- `MISSED` means the old system ran the mirror and mirrord would not have.
- `EXTRA` means mirrord would have run it and the old system did not.
- Unpaired entries within the tolerance of the window edges are ignored.
- Old runs that match no mirror are listed separately.
- Disabled mirrors are listed as `off` and are not counted.

Exit 0 means no problems. Every remaining MISSED or EXTRA needs an
explanation, for example a manual run in the old panel or an old run delayed
past the tolerance by its own locks. Otherwise fix the schedule and run the
shadow window again.

**Limit of shadow mode:** a shadow decision is "would enqueue now". It does
not model the concurrency limits (`max_per_volume: 1`, `max_per_upstream: 1`,
`max_global: 2`). After going live, a long sync can delay others on the same
volume. Compare these limits with the old system's concurrency settings
before phase 2, and watch queue times in `ctl status` after each batch.

### 1.4 `migrate cutover-check`

```sh
mirrord migrate cutover-check -old-db /opt/mirror-manager/var/db/mirror-manager.db
```

`-old-db` adds a check that matters from phase 2 on: a mirror that mirrord
runs live (enabled, `shadow: false`) must not still be enabled in the old
manager. The old scheduler/worker would run it too, and its worker takes no
`legacy_lock` flock, so both would rsync into the same tree at once.
`migrate plan -old-db …` reports the same case as UNEXPECTED.

The table is PASS, WARN, FAIL or INFO. Exit 1 means at least one FAIL. Before
phase 2 there must be **no FAIL**. WARNs need a decision.

| Check | Fix |
|---|---|
| volume `FAIL` (not mounted or wrong UUID) or `WARN` (no UUID) | Fill `uuid:` (0.1 item 5). |
| legacy-lock `WARN` (file missing) | Fine if cron has not run since boot (the old manager does not create it); mirrord creates it. A wrong path is not fine. |
| script `FAIL` | 0.1 item 4. |
| fetcher secret, DB group, notification and signing secrets | Rerun `deploy/install.sh --binary …` (it fixes owners and modes), or `chmod 0600` the secret. |
| cron `WARN` | Active crontab sync lines. Expected while cron owns a mirror. It becomes `FAIL` when the same mirror runs live in mirrord without the same flock. |
| old-db `FAIL` | The mirror runs live in mirrord and its task is still enabled in the old manager: disable it there (2.2 step 2). |
| volume `WARN` "without nosuid,nodev" | Add `nosuid,nodev` to the volume's fstab line and `mount -o remount,nosuid,nodev <mount>` (RUNBOOK §8). |

The instant-mirror ownership check runs only once `ondemand.yaml` is in
`/etc/mirrord`. Run it again in phase 4 (step 4.2).

## Phase 2 — synced mirrors, batch by batch

**Mechanism.** `shadow` is global, so going live affects every mirror that is
`enabled: true`. Phase 2 therefore starts by enabling **only the first
batch** and turning shadow off. Each later batch is "disable in the old
system, then enable in mirrors.yaml".

Suggested batches, from the old migration plan:

| Batch | Mirrors | Note |
|---|---|---|
| P (pilot) | raspbian, manjaro, archlinux | low risk, independent upstreams |
| H1 | debian, debian-security, debian-cd, linuxmint, linuxmint-iso | /mnt2 |
| H2 | kali, kali-images, mariadb | netcologne |
| H3 | almalinux, epel, cloudlinux, cloudlinux-swng, plesk-linux, plesk-win | /mnt |
| H4 | freebsd, gentoo, gentoo-portage | /mnt3; 0.1 item 3 for freebsd |
| H5 | ubuntu, ubuntu-releases | scripts; last; 0.1 item 4 |

Start each batch at least one hour away from its mirrors' next fire. The
smallest gap between two fires of one mirror is 6 h.

### 2.1 Before the pilot: defer the site, rsyncd and instant mirrors

With `shadow: false`, the agent also builds the public site into the webroot,
writes the rsyncd module file and generates instant-mirror vhosts. The old
system still owns all three until phases 3 and 4. So:

```sh
mv /etc/mirrord/site.yaml /root/mirrord-cutover/site.yaml   # no site.yaml = no site build
test ! -e /etc/mirrord/ondemand.yaml                        # instant mirrors: phase 4
grep -n -A1 '^rsyncd:' /etc/mirrord/mirrord.yaml            # enabled: false
```

Do not rerun `install.sh` during phase 2: it recreates a missing `site.yaml`
from the example. If you must rerun it, move the file away again afterwards.

### 2.2 Cut over one batch

Take the pilot as the example.

1. **mirrors.yaml.** Set `enabled: true` on the batch and `enabled: false`
   on every mirror that is not yet migrated. For the pilot, that means all
   others. Do **not** reload yet.
2. **Stop the old owner of each mirror in the batch:**
   - Old manager: in the old panel, disable the task's schedule (or the task).
     Make sure no job of it is queued or running there.
   - Cron: comment out exactly that line with `crontab -e`, and keep the
     backup.

   Then confirm that no old sync of these paths is still running:

   ```sh
   pgrep -af 'rsync .*(/mnt3/raspbian|/mnt3/manjaro|/mnt2/archlinux)'
   ```

3. **Pilot only:** set `shadow: false` in mirrord.yaml.
4. **Apply:**

   ```sh
   mirrord check-config && mirrord ctl reload
   mirrord ctl status            # mode live; only the batch is enabled; no WARNING lines
   mirrord migrate cutover-check -old-db /opt/mirror-manager/var/db/mirror-manager.db   # no FAIL
   ```

5. Optionally start the first sync at once and watch it, instead of waiting
   for the schedule:

   ```sh
   mirrord ctl run raspbian
   ```

   Watch it in the panel's live log, or `tail -f` the run log.

**Validation before the next batch.** Each mirror needs **two consecutive
successful scheduled runs**:

- The state is `success` or `no_change`.
- Health is `healthy` (or `lagging` that clears).
- The transferred bytes are plausible compared with the old runs: neither zero
  nor a full re-download.
- The trace file is written where configured (debian).
- No `run_failed` alert arrived.

**Rollback of one mirror:**

```sh
mirrord ctl stop <id>                           # if a run is active
# mirrors.yaml: enabled: false for <id>
mirrord check-config && mirrord ctl reload
# old system: re-enable the task's schedule, or uncomment the cron line
```

**Rollback of everything so far:** set `shadow: true` and run `ctl reload`.
In shadow mode the agent cancels every queued run (retries and manual runs
left from live mode), so none of them starts later when shadow is switched
off again; a run that is already **running** is left to finish, so stop it
first with `mirrord ctl stop <id>` (`mirrord ctl status` lists them). Then
re-enable all batch mirrors in the old system. Synced data needs no
rollback: rsync with the same flags (D1–D5 do not change the result; D6/D7
only refuse escaping symlinks, setuid bits, device files and upstream
owners) leaves the tree as the old system would have.

### 2.3 Later batches

Repeat 2.2 steps 1, 2, 4 and 5 for H1 to H5 (shadow is already off). For H5
(ubuntu), confirm items 4 and 5 of 0.1 once more, and watch the first runs
until they finish: they are two-stage and run up to 12 h.

## Phase 3 — retire the old scheduler; public site and rsyncd

Do this when all 22 mirrors run in mirrord and have passed validation.

### 3.1 Stop the old scheduler and worker

At this point they run nothing that matters. They still build the old public
site and sample health and storage for the old panel.

```sh
systemctl disable --now mirrormgr-scheduler mirrormgr-worker
crontab -l -u root | grep -v '^[[:space:]]*#'   # only non-sync lines left (e.g. acme.sh --cron)
```

`mirrormgr-web` and `mirrormgr-ondemand` stay up for now.

**Rollback:** `systemctl enable --now mirrormgr-scheduler mirrormgr-worker`.
Disable the mirrors in mirrors.yaml **first**, because the old worker and
mirrord do not share locks.

### 3.2 Public site

1. Back up the old site files at the top of the webroot. **Never the mirror
   trees.** The listing from 0.2 tells you which names exist. Typically:

   ```sh
   cd /mnt/mirror.hostbaran.com
   tar -czf /root/mirrord-cutover/old-site.tgz index.html js css assets robots.txt sitemap.xml setup.sh setup.sh.sha256 mirrors.json 2>/dev/null; ls -l /root/mirrord-cutover/old-site.tgz
   ```

2. Put the site data back and validate it. Then reload: the agent builds the
   site at once.

   ```sh
   install -m 0640 -o root -g mirrord /root/mirrord-cutover/site.yaml /etc/mirrord/site.yaml
   mirrord check-config            # renders the site in memory
   mirrord ctl reload
   mirrord ctl status              # no site warning
   ls -l /mnt/mirror.hostbaran.com/index.html /mnt/mirror.hostbaran.com/status.json
   ```

   The build writes only its own files. It never writes through or deletes a
   mirror symlink. It creates a missing `<web_name>` symlink only when nothing
   exists under that name.
3. **nginx vhost.**
   1. Find the old public-site vhost: `grep -n 'server_name mirror.hostbaran.com' "$B/nginx-T.txt"`.
   2. Compare it with `/usr/local/share/mirrord/nginx/mirrord-site.conf`,
      keeping the certificate paths and any extra locations the old one had.
   3. Then swap them:

      ```sh
      cp /usr/local/share/mirrord/nginx/mirrord-site.conf /etc/nginx/conf.d/   # edited
      mv /etc/nginx/sites-enabled/<old-site-vhost> /root/mirrord-cutover/      # the symlink only
      nginx -t && systemctl reload nginx
      curl -sI https://mirror.hostbaran.com/ ; curl -s https://mirror.hostbaran.com/mirrors.json | head -c 300
      curl -sI http://mirror.hostbaran.com/debian/dists/stable/InRelease   # mirror trees still served over http
      ```

**ACME webroot.** The mirrord vhosts serve
`/.well-known/acme-challenge/` from `/var/www/mirrord-acme`. The old ones
used `/var/www/mirror-manager-acme`.

1. Point acme.sh at the new webroot for every domain now served by a mirrord
   vhost. That is `Le_Webroot` in `~/.acme.sh/<domain>_ecc/<domain>.conf`.
2. Test without issuing anything:

```sh
install -d /var/www/mirrord-acme/.well-known/acme-challenge
echo ok > /var/www/mirrord-acme/.well-known/acme-challenge/t
curl -s http://mirror.hostbaran.com/.well-known/acme-challenge/t; rm /var/www/mirrord-acme/.well-known/acme-challenge/t
```

**Rollback:**

```sh
rm /etc/nginx/conf.d/mirrord-site.conf
mv /root/mirrord-cutover/<old-site-vhost> /etc/nginx/sites-enabled/
nginx -t && systemctl reload nginx
mv /etc/mirrord/site.yaml /root/mirrord-cutover/site.yaml && mirrord ctl reload
tar -C /mnt/mirror.hostbaran.com -xzf /root/mirrord-cutover/old-site.tgz
```

### 3.3 rsyncd

1. Set `rsyncd.enabled: true`, then run `check-config` and `ctl reload`.
   The agent writes `/etc/rsyncd.d/mirrord.conf`, one read-only module per
   mirror with `publish.rsync_module`.
2. Compare it with the module stanzas in `/etc/rsyncd.conf`.
3. Then, in one edit of `/etc/rsyncd.conf`:
   - delete the old stanzas for the same module names;
   - keep the global settings;
   - add the line `&include /etc/rsyncd.d`.
4. Apply and test:

   ```sh
   systemctl restart rsync          # Ubuntu unit name (rsyncd on RHEL)
   rsync rsync://localhost/ ; rsync --list-only rsync://localhost/debian/ | head -3
   ```

**Rollback:** restore `/etc/rsyncd.conf` from the backup, restart rsyncd, and
set `rsyncd.enabled: false`.

## Phase 4 — instant mirrors (all at once)

### 4.1 Prepare (no user-visible change)

1. Copy the imported `ondemand.yaml` aside and review it:
   - ids: renamed ids are listed in the import warnings;
   - `root`: it must be under a volume and **outside `/var`**;
   - `tls.mode`;
   - limits.

   Do not install it yet.
2. **Hand the cache trees to the fetch user.** The old fetcher ran as root,
   so the trees are root-owned. The old root fetcher keeps working on
   chowned trees, so do this ahead of time. It can take long on big caches:

   ```sh
   # for every root: in ondemand.yaml
   chown -R mirrord-fetch:mirrord-fetch /mnt/<root>
   ```

3. Re-run the check with the file in a scratch directory:

   ```sh
   mkdir -p /root/mirrord-cutover/cfg && cp -a /etc/mirrord/{mirrord,mirrors}.yaml /root/mirrord-cutover/cfg/
   cp /root/mirrord-import/ondemand.yaml /root/mirrord-cutover/cfg/
   mirrord check-config -dir /root/mirrord-cutover/cfg
   mirrord migrate cutover-check -dir /root/mirrord-cutover/cfg -crontab none
   ```

   `-dir` points away from `/etc/mirrord`, so pass `-fetcher-secret
   /etc/mirrord/fetcher-admin.secret` if the secret check should run too.
4. Look up the old vhosts and the old log format. The import warnings name
   the old site files:

   ```sh
   ls -l /etc/nginx/sites-enabled/ /etc/nginx/conf.d/od-logformat.conf
   ```

### 4.2 Switch (no gap)

Run the steps in one sitting. The new fetcher listens on its unix socket
beside the old one on `127.0.0.1:8301`, so the old vhosts keep working
(cache hits and misses) until nginx switches to the new ones in step 4, and
the old fetcher is stopped only after that. Do **not** stop
`mirrormgr-ondemand` before step 4: the old vhosts send `X-OD-Mirror: <old
name>` (the full domain), which mirrord's fetcher does not know (import
renames it), so a `ttl > 0` mirror would answer 404 to every request,
cached files included, until the nginx swap.

```sh
# 1. last ownership pass (files the old fetcher created since 4.1)
find /mnt/<root> ! -user mirrord-fetch -exec chown -h mirrord-fetch:mirrord-fetch {} +

# 2. config in place; the agent writes /etc/nginx/mirrord/*.conf. nginx does not include that
#    directory yet, so this changes nothing that is served.
install -m 0640 -o root -g mirrord /root/mirrord-import/ondemand.yaml /etc/mirrord/ondemand.yaml
mirrord check-config && mirrord ctl reload
ls /etc/nginx/mirrord/            # 00-od-logformat.conf, ondemand-<id>.conf

# 3. start the new fetcher beside the old one (it gets no traffic yet)
systemctl enable --now mirrord-fetcher
ls -l /run/mirrord-fetcher/       # fetch.sock (group www-data on Ubuntu, 0660), admin.sock (0600)

# 4. nginx swap: old instant vhosts + old log_format out, the mirrord include in
mkdir -p /root/mirrord-cutover/old-ondemand
mv /etc/nginx/sites-enabled/<old-instant-vhost>... /root/mirrord-cutover/old-ondemand/
mv /etc/nginx/conf.d/od-logformat.conf /root/mirrord-cutover/old-ondemand/
cp /usr/local/share/mirrord/nginx/mirrord-ondemand.conf /etc/nginx/conf.d/
nginx -t && systemctl reload nginx     # if nginx -t fails: run the rollback below at once
mirrord ctl reload                     # agent re-tests and reloads with its include active

# 5. retire the old fetcher once the old nginx workers are gone (their
#    in-flight downloads finish first)
sleep 60; systemctl disable --now mirrormgr-ondemand
mirrord migrate cutover-check          # no FAIL (its cache walk is slow on big roots; nothing waits for it now)
```

If `nginx.fetcher_addr` was set to `127.0.0.1:8301` instead of the default
unix socket, the two fetchers cannot run together: step 3 must then stop
`mirrormgr-ondemand` first, every instant-mirror request (with `ttl > 0`,
cache hits included) answers 404 or 502 until step 4, and steps 3 and 4
must run back to back with `cutover-check` after step 4.

**Verify:**

```sh
mirrord ctl status                                   # no nginx:/fetcher:/fetcher_down warnings
curl -sI https://<domain>/<a file that is cached>    # 200, served from disk
curl -sI https://<domain>/<a file that is not>      # 200 after the download
tail -n 3 /var/lib/mirrord/ondemand/events.log       # fetch_ok
tail -n 3 /var/log/nginx/mirrord/<id>.log
journalctl -u mirrord-fetcher -o cat -n 20           # no unwritable_dirs
```

**Rollback:**

```sh
rm /etc/nginx/conf.d/mirrord-ondemand.conf
mv /root/mirrord-cutover/old-ondemand/od-logformat.conf /etc/nginx/conf.d/
mv /root/mirrord-cutover/old-ondemand/<old-instant-vhost>... /etc/nginx/sites-enabled/
nginx -t && systemctl reload nginx
systemctl disable --now mirrord-fetcher
systemctl start mirrormgr-ondemand
mv /etc/mirrord/ondemand.yaml /root/mirrord-cutover/ && mirrord ctl reload
```

The cache files stay valid for both fetchers, because the on-disk layout is
the same. The root-run old fetcher can write into the chowned trees.

Notes:

- install.sh detects the nginx worker group (`www-data` on Ubuntu). If nginx
  runs its workers under another group, pass `--nginx-group` to `install.sh`: it sets the group of `/run/mirrord-fetcher`
  (and of `/run/mirrord-panel`).
- Access-log statistics start fresh in mirrord. The old
  `/opt/mirror-manager/var/logs/od-access` is not imported.
- Repeat the ACME webroot change from 3.2 for every instant-mirror domain
  with `tls.mode: acme`.

## Phase 5 — panel; retire the old web UI

1. Optionally move the old panel host name to mirrord:
   1. Edit `/etc/nginx/conf.d/mirrord-panel.conf` with the server name
      `mirror-manager.hostbaran.com` and its certificate in
      `/etc/nginx/ssl/mirror-manager.hostbaran.com_EC256/`.
   2. Move the old vhost symlink `/etc/nginx/sites-enabled/mirror-manager`
      out.
   3. Run `nginx -t && systemctl reload nginx`.
2. Create the other panel users (RUNBOOK §12).
3. Stop the old web UI:

   ```sh
   systemctl disable --now mirrormgr-web
   ```

   The old UI also had nginx-site and certificate management, which mirrord
   does not replace. Certificate renewal continues through `acme.sh --cron`,
   which is independent of both systems.

**Rollback:**

```sh
systemctl enable --now mirrormgr-web
```

Then restore the old vhost symlink, and run `nginx -t` and
`systemctl reload nginx`.

## Phase 6 — clean-up (after 30 quiet days)

- Keep `/opt/mirror-manager`, its DB and the backups in
  `/root/mirrord-cutover` for at least 30 days. They are the rollback.
- Then archive `/opt/mirror-manager` off the host. Remove the old units
  (`mirrormgr-*.service`), the old vhost files you moved aside, and
  `/var/www/mirror-manager-acme`.
- Optionally drop `legacy_lock` from mirrors that no longer have a cron line,
  and move mirrors from `legacy-*` to a clean profile one at a time, as a
  separate change (ADR 0001).
- If item 4 of 0.1 showed that the scripts write nothing under `/root`,
  remove `ReadWritePaths=-/root` from the agent unit. Run `deploy/install.sh`
  from an edited checkout, or keep the change in a drop-in
  `systemctl edit mirrord-agent`.

## Full rollback (any time before phase 6)

Undo the phases in reverse order:

| Phase | Undo |
|---|---|
| 5 | Start `mirrormgr-web`. |
| 4 | The 4.2 rollback. |
| 3 | Restore the rsyncd.conf and the site vhost; untar the old site files; start `mirrormgr-scheduler` and `mirrormgr-worker`. |
| 2 | `mirrord ctl stop <id>` for every running run (`ctl status`), set `shadow: true`, run `mirrord ctl reload` (queued runs are cancelled), re-enable every task in the old system (or `crontab "$B/crontab.root"`). |

Then:

```sh
systemctl disable --now mirrord-panel mirrord-fetcher mirrord-agent
```

Nothing in the old DB was ever written by mirrord. Mirror data needs no
rollback.
