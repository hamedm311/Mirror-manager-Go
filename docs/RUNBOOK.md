# mirrord runbook

Daily operation of mirrord on the mirror host. Every command, flag and path
below was checked against the code and the files in `deploy/`.

- Design background: [ARCHITECTURE.md](ARCHITECTURE.md).
- First install and switch from the old system: [MIGRATION.md](MIGRATION.md).

All commands run as **root** unless stated otherwise. `mirrord ctl` talks to
`/run/mirrord/agent.sock`, which only root and the panel user may use.

## 1. What runs where

| Unit | User | Listens | Writes |
|---|---|---|---|
| `mirrord-agent` | root | `/run/mirrord/agent.sock` | the DB, run logs, webroot site files, `/etc/nginx/mirrord/`, `/etc/rsyncd.d/mirrord.conf`, mirror trees (rsync) |
| `mirrord-panel` | mirrord-panel | `/run/mirrord-panel/panel.sock` (nginx proxies to it) | nothing (DB opened read-only) |
| `mirrord-fetcher` | mirrord-fetch | `/run/mirrord-fetcher/fetch.sock` (misses, group nginx 0660), `/run/mirrord-fetcher/admin.sock` (admin: purge/reload, 0600) | instant-mirror roots, `/var/lib/mirrord/ondemand/events.log` |

| Path | Content |
|---|---|
| `/etc/mirrord/mirrord.yaml` | Global settings: volumes, limits, notifications, `shadow`, nginx, rsyncd. |
| `/etc/mirrord/mirrors.yaml` | Synced mirrors. Required: the agent does not start without it. |
| `/etc/mirrord/ondemand.yaml` | Instant mirrors. Optional. |
| `/etc/mirrord/site.yaml` | Public site content. Optional: no file means no site build. |
| `/etc/mirrord/fetcher-admin.secret` | Shared secret between the agent and the fetcher. 0600, owner mirrord-fetch. |
| `/etc/mirrord/secrets/` | Notification and signing secrets. 0700 root; each file 0600. |
| `/etc/mirrord/scripts/` | Allow-listed sync scripts (the other allowed place is `/root`). |
| `/var/lib/mirrord/mirrord.db` (+ `-wal`, `-shm`) | Runtime state: runs, health, users, sessions, audit, notifications. root:mirrord-panel 0640. |
| `/var/lib/mirrord/logs/runs/YYYY/MM/DD/run-<id>.log` | One log per sync run. |
| `/var/lib/mirrord/backups/mirrord-YYYYMMDD.db` | Daily DB backups. 0600 root. |
| `/var/lib/mirrord/ondemand/events.log` | Fetcher events. The fetcher rotates it itself (`.1` to `.3`). |
| `/var/log/nginx/mirrord/<id>.log` | Instant-mirror access logs (`od_hitmiss`), rotated by `/etc/logrotate.d/mirrord`. |
| `/etc/nginx/mirrord/` | Generated instant-mirror vhosts. Never edit them by hand. |
| `/run/mirrord/locks/<mirror>.lock` | Per-mirror flock files. |

Times in `ctl status`, the schedules in `mirrors.yaml` and `check-config`
output are **UTC**. `timezone:` in mirrord.yaml (default Asia/Tehran) affects
only display and the time of the daily maintenance (03:30 local).

## 2. Start, stop, status

```sh
systemctl start   mirrord-agent mirrord-fetcher mirrord-panel
systemctl stop    mirrord-panel mirrord-fetcher mirrord-agent
systemctl restart mirrord-agent
systemctl status  mirrord-agent
mirrord ctl status
```

- **Stopping or restarting the agent interrupts running syncs.** The agent
  sends SIGTERM to each sync's process group, then SIGKILL after
  `limits.stop_grace` (30 s). The runs are recorded as `interrupted`. Run
  `mirrord ctl status` first and restart when no long sync is running. An
  interrupted mirror syncs again at its next scheduled time at the latest, or
  start it at once with `mirrord ctl run <id>`.
- `systemctl reload mirrord-agent` sends SIGHUP, which is the same as
  `mirrord ctl reload`.
- The panel starts without the agent and shows the agent as unreachable.
- `mirrord ctl status` shows:
  - the agent version, pid and start time;
  - the mode: `live`, or `SHADOW (nothing is executed)`;
  - **WARNING** lines;
  - the queue and running syncs;
  - limiter slots;
  - notification channels;
  - the volumes table;
  - per-mirror health.

  Add `-json` (before the command: `mirrord ctl -json status`) for the raw
  answer.
- Status warnings are the first place to look. They include:
  - rejected reloads;
  - nginx, rsyncd, site and fetcher generation failures (`nginx: …`,
    `rsyncd: …`, `fetcher: …`);
  - `fetcher_down: …`;
  - unusable notification channels.

`mirrord ctl` exit codes:

| Code | Meaning |
|---|---|
| 0 | OK |
| 1 | The agent answered with an error. |
| 2 | Usage error. |
| 3 | The agent is unreachable. |

## 3. `mirrord ctl` reference

```
mirrord ctl [-socket PATH] [-timeout D] [-json] <command> [args]

status                      agent state, queue, running syncs, volumes, health
run ID                      queue a manual sync of mirror ID
stop ID                     cancel the queued / interrupt the running sync of ID
pause ID | resume ID        operator pause toggle (does not stop a running sync)
reload                      re-read the YAML config (an invalid config is rejected)
purge ID [PATH]             purge an instant mirror (whole mirror without PATH)
user-add NAME -role ROLE    create a panel user (viewer|operator|admin)
passwd NAME                 set a user's password; revokes the user's sessions
```

Every ctl action is audited as `ctl:<login>`, or `ctl:<user>+sudo` under sudo.

## 4. Changing configuration

The YAML files are the configuration. The DB stores runtime state only (plus
the pause toggle). The procedure is always the same:

```sh
cp -a /etc/mirrord/mirrors.yaml /root/mirrors.yaml.$(date +%Y%m%d%H%M)  # keep the old version
vi /etc/mirrord/mirrors.yaml
mirrord check-config                 # validates all files, prints every mirror's argv
mirrord ctl reload                   # or: systemctl reload mirrord-agent
mirrord ctl status                   # "last reload REJECTED: …" if it failed
```

- `mirrord check-config [-dir DIR]` exits with 0 when the config is valid, 1
  when it is invalid and 2 on a usage error. It validates:
  - `mirrord.yaml`, `mirrors.yaml` and `ondemand.yaml`;
  - `site.yaml`, rendered in memory against `mirrors.yaml`.

  It prints the exact rsync argv of every mirror. Read it before reloading.
- **An invalid config is rejected by the reload and the previous config stays
  active.** Fix the file and reload again.
- The agent reads secrets (`token_file`, `password_file`, `sign_key`) again on
  every reload.
- Files must stay readable by the panel and the fetcher: `root:mirrord 0640`.
  After creating a new file, run:

  ```sh
  chown root:mirrord /etc/mirrord/X.yaml && chmod 0640 /etc/mirrord/X.yaml
  ```

### 4.1 Add a mirror

Add an entry to `mirrors.yaml`. `deploy/examples/mirrors.yaml` documents
every field. The fields that matter:

- `id`: lowercase letters, digits and `-`. It is also the default web name.
- `volume`: an `id` from `volumes:` in mirrord.yaml. `path` must be under that
  volume's mount.
- `upstreams`: `rsync://host[:port]/module/path`. Several upstreams are tried
  in order on transient failures. The `host::module` form is not accepted.
- `schedule`: a 5-field cron expression in **UTC**.
- `profile`: one of the following.
  - `rsync-archive`, `rsync-iso`, `rsync-plain`: recommended for new mirrors.
  - `legacy-rhel`, `legacy-cloudlinux`, `legacy-mariadb`, `legacy-debian`,
    `legacy-arch`: the old cron flag sets, see
    [ADR 0001](adr/0001-rsync-profiles.md).
  - `script`: needs `script:` with an absolute path under `/root` or
    `/etc/mirrord/scripts`. The script must be executable and start with
    `#!`.
- Typed options only: `excludes`, `delete`, `bwlimit`, `timeout`,
  `io_timeout`, `priority`. Free-text rsync flags do not exist.
- `health.kind` (`apt`, `yum`, `pacman`, `bsd`, `gentoo`, `iso`, `generic`).
  `generic` needs `sentinel`. `max_age` defaults to twice the schedule period,
  with a minimum of 6 h.
- `publish.https` lists the mirror on the public site.
  `publish.rsync_module` adds a module to rsyncd.
- `enabled: true`. The default is false.

Then:

1. Run `check-config` and then `ctl reload`.
2. Optionally run `mirrord ctl run <id>` for the first sync.
3. The site build creates the webroot symlink `<web_name>` pointing to the
   mirror path only when nothing exists under that name.

### 4.2 Edit or disable a mirror

1. Edit the entry, run `check-config`, then `ctl reload`.
2. To take a mirror out of service, set `enabled: false`:
   - its queued runs are cancelled;
   - it is no longer scheduled or health-checked;
   - `ctl run` refuses it.
3. **A sync that is already running continues.** Stop it with
   `mirrord ctl stop <id>`.

Deleting the entry does the same. mirrord never deletes mirror data, and the
site build never deletes webroot symlinks; remove them yourself if wanted.

### 4.3 Pause versus disable

| | `mirrord ctl pause ID` | `enabled: false` |
|---|---|---|
| Stored in | DB (`mirror_state.paused`), survives restarts | mirrors.yaml |
| Scheduled runs | not started | not started |
| Manual `ctl run` | **allowed** | refused |
| Running sync | keeps running (use `ctl stop`) | keeps running (use `ctl stop`) |
| Health checks | recorded, **no notifications** | not checked |
| Use for | short maintenance, upstream outage, investigating | taking a mirror out of service |

Undo a pause with `mirrord ctl resume ID`. The panel has the same buttons
(operator role).

## 5. Manual run and stop

```sh
mirrord ctl run debian      # → "mirror debian: run 1234 queued"
mirrord ctl stop debian     # cancels a queued run, or SIGTERM→SIGKILL the running one
```

- A manual run waits for the same limits as a scheduled run:
  - `max_global`, 2 by default;
  - `max_per_volume`, 1 by default;
  - `max_per_upstream`, 1 by default;
  - the mirror's flock and its `legacy_lock`.

  It also runs the same volume preflight. `ctl status` shows it as queued
  until a slot is free.
- A mirror can have only one queued or running run at a time. A second
  `ctl run` answers `already has a queued or running run`.
- In shadow mode, `ctl run` only records a `shadow` row. Nothing is executed.

## 6. Instant mirrors

Instant mirrors are configured in `/etc/mirrord/ondemand.yaml`; see
`deploy/examples/ondemand.yaml`. After any change, run `check-config` and then
`ctl reload`. The reload does the following:

1. It tells the fetcher to re-read its config (`POST /admin/reload` on
   `/run/mirrord-fetcher/admin.sock`; the secret is sent only after
   SO_PEERCRED shows the socket is served by `fetch_user`).
2. It writes `/etc/nginx/mirrord/ondemand-<id>.conf` and
   `00-od-logformat.conf`.
3. It runs `nginx -t`, then reloads nginx. If `nginx -t` fails, it restores
   its previous files and shows an `nginx: …` status warning.

`/etc/nginx/conf.d/mirrord-ondemand.conf` must include
`/etc/nginx/mirrord/*.conf`. It is a one-time manual step; see the sample.

**Add** an instant mirror:

1. Add the entry with `domain`, `origin` (https), `root` and `tls.mode`.
   `root` must be under a volume mount and outside `/var`.
2. Create the root and give it to the fetch user:

   ```sh
   install -d -o mirrord-fetch -g mirrord-fetch -m 0755 /mnt/repo.example.com
   ```

3. Make sure DNS points at the host.
4. TLS depends on `tls.mode`:
   - `acme` (the default): the agent writes the vhost with port 80 only
     until a certificate exists at
     `/etc/nginx/ssl/<domain>_EC256/fullchain.cer` and `private.key`.
     Issue it with acme.sh using the webroot `/var/www/mirrord-acme`, then
     run `ctl reload` again to add port 443.
   - `manual`: set `tls.cert` and `tls.key`.
   - `none`: HTTP only.

**Disable** an instant mirror with `enabled: false`:

- The vhost stays.
- Files already in the cache are still served.
- Every miss answers 404.

Removing the entry removes its vhost on the next reload. The cached files stay
on disk; delete them yourself if wanted.

**Purge** the cache:

```sh
mirrord ctl purge repo-example-com                      # whole mirror
mirrord ctl purge repo-example-com pool/main/x/x_1.deb  # one file
```

- PATH is relative to the root, as it appears in the URL **without the
  leading `/`**.
- Purge-all skips files that are being downloaded at that moment.
- Purge goes through the fetcher's admin endpoint, so the fetcher must be
  running.
- The panel's instant-mirror page has the same action (operator role).

**`ttl`.**

- With `ttl: 0` (classic), a file is fetched once and kept forever. Purge it
  to force a fresh download.
- With `ttl > 0`, the fetcher revalidates the file with the origin after
  `ttl`. If the origin fails, it serves the stale copy for up to
  `stale_grace`.

## 7. Logs

| What | Where |
|---|---|
| Agent, panel, fetcher daemon logs (JSON) | `journalctl -u mirrord-agent`, `-u mirrord-panel`, `-u mirrord-fetcher`; add `-o cat` for the bare JSON lines and `--since "1 hour ago"` to narrow down |
| One sync's rsync output | `/var/lib/mirrord/logs/runs/YYYY/MM/DD/run-<id>.log`, or the panel: mirror → run → live log (streams while the run is active) |
| Why a run was (not) started, retries, stop requests | the run's events in the panel run page; agent journal |
| Instant-mirror hits/misses | `/var/log/nginx/mirrord/<id>.log` (`od_hitmiss`; empty upstream address = hit) |
| Fetcher outcomes | `/var/lib/mirrord/ondemand/events.log` (`fetch_ok`, `revalidated`, `not_modified`, `stale_served`, `fetch_fail`, `parallel_fail`, `neg_cache`) |
| Every operator action | panel → Audit (admin), from the `audit_log` table |

```sh
journalctl -u mirrord-agent -o cat --since today | grep '"level":"ERROR"'
ls -t /var/lib/mirrord/logs/runs/$(date -u +%Y/%m/%d)/ | head
```

**Retention.** The agent runs a daily job at 03:30 local time. It keeps:

| Data | Kept for |
|---|---|
| Run logs | 90 d |
| Runs | 2 y |
| Health checks | 90 d |
| Volume samples | 30 d |
| Notifications | 90 d |
| Audit log | 2 y |
| DB backups | 14 files |

These are set under `retention:` in mirrord.yaml.

## 8. What the states mean

**Run states**

| State | Meaning |
|---|---|
| `queued` | Waiting for its time, a limiter slot or a lock. |
| `running` | rsync or the script is running. |
| `success` | Exit 0 and something was transferred or deleted. |
| `no_change` | Exit 0 and nothing changed. This is normal. |
| `warn` | rsync exit 24: some files vanished during the transfer. Usually harmless. |
| `failed` | Any other exit code, or the preflight failed. |
| `interrupted` | Stopped by `ctl stop`, a timeout, an agent restart or a reboot. |
| `cancelled` | A queued run that was removed: the mirror was disabled, paused or deleted, or the run was stopped before it started. |
| `shadow` | Shadow mode recorded what it would have run. Nothing was executed. |

- Transient failures are retried after 15 min and then 60 min, up to
  `max_attempts` (2) in total. Transient means rsync exit 5, 10, 12, 23, 30
  or 35, or a timeout.
- `run_failed` is notified only when no retry is planned.

**Health states.** Freshness is judged against upstream, not against "the last
sync changed nothing".

| State | Meaning | Action |
|---|---|---|
| `healthy` | Local metadata (InRelease, repomd.xml, …) is as new as upstream. | none |
| `lagging` | Upstream is newer, but the last success is younger than `max_age`. | Normal between syncs. Act only if it persists past `max_age`. |
| `stale` | Last success older than `max_age`, **or** 3 or more consecutive failed syncs. | See §13.4. |
| `broken` | Volume or preflight failure: not mounted, wrong UUID, below `min_free`, or path outside the volume. | See §13.1. |
| `unknown` | Not checked yet, or neither the local nor the upstream sentinel could be read. | Check `health.kind` / `sentinel`. Check the upstream. |

**Volumes** in `ctl status`:

| State | Meaning |
|---|---|
| `ok` | Mounted, correct UUID, below `warn_pct`. |
| `NOT MOUNTED` | Not mounted, or the wrong filesystem is mounted. |
| `PROBLEM` | Above `warn_pct`, above `crit_pct`, or under `min_free`. |

The volume UUID check runs only when `uuid:` is set for the volume. **Set it.**

**Mount every volume `nosuid,nodev`.** The mirror trees hold third-party
upstream content written by the root agent. rsync already strips
setuid/setgid bits (`--chmod=ug-s`), never creates device files or keeps
upstream owners, and drops symlinks that leave the tree (`--safe-links`;
ADR 0001 D6/D7). The mount options are the second line of defence, and
nothing on a mirror volume needs to be executed setuid or opened as a device:

```
# /etc/fstab
UUID=<uuid>  /mnt2  xfs  defaults,nosuid,nodev  0 0
```

Apply it with `mount -o remount,nosuid,nodev /mnt2`. The agent logs
`volume mounted without hardening options` once per volume, and
`mirrord migrate cutover-check` reports it as WARN.

Trees synced by the old cron (or by mirrord before D6/D7) may still
contain what the new flags prevent. Check once per volume:

```sh
find /mnt2 -xdev -type l -lname '/*' -print          # absolute symlinks
find /mnt2 -xdev -type l -lname '*../*' -print       # review: may escape the tree
find /mnt2 -xdev \( -perm -4000 -o -perm -2000 \) -type f -print   # setuid/setgid
find /mnt2 -xdev \( -type b -o -type c \) -print      # device files
```

Remove what you find, or `chmod ug-s` it. rsync with `--safe-links` ignores an
unsafe link but leaves one that already exists in place (verified with
rsync 3.2, also with `--delete-after`), so remove those by hand.

## 9. Notifications

Events:

- `run_failed`
- `mirror_stale`, `mirror_recovered`
- `volume_low`, `volume_unmounted`, `volume_recovered`
- `fetcher_down`, `fetcher_recovered`

The message texts are Persian. Every event is stored in the panel inbox
(Notifications) and delivered to each configured channel.

**Telegram:**

```sh
install -d -m 0700 /etc/mirrord/secrets
( umask 077; printf '%s\n' 'BOT_TOKEN_FROM_BOTFATHER' > /etc/mirrord/secrets/telegram-token )
```

```yaml
# mirrord.yaml
notify:
  dedup_window: 6h
  telegram:
    token_file: /etc/mirrord/secrets/telegram-token
    chat_ids: [123456789]          # the bot must have been started in / added to each chat
```

**SMTP.** STARTTLS is mandatory; a server without it is refused.

```sh
( umask 077; printf '%s\n' 'SMTP_PASSWORD' > /etc/mirrord/secrets/smtp-password )
```

```yaml
notify:
  smtp:
    host: smtp.example.com
    port: 587
    username: mirror@example.com
    password_file: /etc/mirrord/secrets/smtp-password
    from: mirror@example.com
    to: [ops@example.com]
```

Then run `check-config` and `ctl reload`, and check the channels in
`mirrord ctl status`:

- `notify:` lists the active channels, or shows `NONE`.
- A secret file whose mode is not 0600 or stricter disables that channel only.
  A status warning says so.
- `notify_channels` in `mirrord ctl -json status` gives the same list.
- Delivery results ("ok" or "error: …") are stored with each notification in
  the panel inbox.

**Dedup.**

- The same (event, subject) is suppressed for `dedup_window`. A higher
  severity breaks through.
- A stale or broken mirror is re-sent once per window while the problem
  lasts.
- Recovery events are always sent, and they reset the dedup.
- Paused mirrors are never notified.

## 10. Backup and restore of the state DB

**What to back up.** The configuration is the YAML in `/etc/mirrord`, so back
up the whole directory, including `secrets/` and `fetcher-admin.secret`. The
DB holds only runtime state:

- run history and health;
- **panel users, password hashes and TOTP secrets**;
- sessions;
- the audit log;
- notifications;
- pause toggles.

**Automatic backups.**

- Each day at 03:30 local time, the agent writes a consistent copy
  (`VACUUM INTO`) to `/var/lib/mirrord/backups/mirrord-YYYYMMDD.db` (0600
  root).
- It keeps the newest 14 (`retention.backups`). Only files with exactly that
  name pattern are rotated, so put manual copies there under another name.
- Copy `/var/lib/mirrord/backups/` and `/etc/mirrord/` off the host with your
  normal backup tool.

**Manual backup** (for example before an upgrade). The agent holds the DB
open, so stop it for a file-level copy:

```sh
systemctl stop mirrord-panel mirrord-agent
mkdir -p /root/mirrord-db-$(date +%Y%m%d%H%M) && cp -a /var/lib/mirrord/mirrord.db* "$_"/
systemctl start mirrord-agent mirrord-panel
```

**Restore.**

```sh
systemctl stop mirrord-panel mirrord-agent
cd /var/lib/mirrord
mkdir -p /root/mirrord-db-broken && mv mirrord.db mirrord.db-wal mirrord.db-shm /root/mirrord-db-broken/ 2>/dev/null
cp backups/mirrord-20261201.db mirrord.db          # the backup to restore
chown root:mirrord-panel mirrord.db && chmod 0640 mirrord.db
systemctl start mirrord-agent mirrord-panel
mirrord ctl status
```

- Never copy a backup over a DB while the agent runs.
- Never restore a `mirrord.db` without removing the old `-wal` and `-shm`
  files.
- Anything after the backup is lost: runs, users created, password changes.
  Runs that were `running` in the backup are marked `interrupted` at start.

## 11. Upgrading the binary

1. Build the new binary; see README.md.
2. Back up the DB (§10). **A newer binary may migrate the DB schema on start,
   and an older binary refuses a newer schema** ("has version N, binary knows
   M"). Rolling back the binary therefore also means restoring the pre-upgrade
   DB.
3. Install it. Existing configs are never overwritten. A changed unit file is
   reinstalled and `daemon-reload` is run.

   ```sh
   deploy/install.sh --binary /path/to/new/mirrord --dry-run   # review
   deploy/install.sh --binary /path/to/new/mirrord
   ```

4. Validate the current config with the new binary:

   ```sh
   mirrord version
   mirrord check-config
   ```

5. Restart when no long sync is running (`mirrord ctl status`). A restart
   interrupts running syncs.

   ```sh
   systemctl restart mirrord-agent
   systemctl restart mirrord-fetcher     # instant-mirror misses fail for ~1 s
   systemctl restart mirrord-panel
   mirrord ctl status
   ```

**Rollback:**

1. Reinstall the previous binary with `install.sh --binary old`.
2. Restore the DB copy from step 2 if the schema changed.
3. Restart.

## 12. Panel users

**Roles:**

| Role | Can do |
|---|---|
| viewer | Look at everything except users, audit and config. |
| operator | Also run, stop, pause, resume, purge, mark notifications read, and view the config. |
| admin | Also reload the config and manage users and audit. **TOTP is mandatory.** |

The panel works over **HTTPS only**: its cookies are `__Host-` and `Secure`.
Its nginx vhost (`deploy/nginx/mirrord-panel.conf`) is closed by default; add
your admin networks to its allow-list.

**First admin.** There is no default user. Create one on the host:

```sh
mirrord ctl user-add admin -role admin
# → user admin (id 1, role admin) created
# → one-time password (shown only now): XXXXXXXXXXXXXXXXXXXX
```

- When stdin is a terminal, or stdin is empty, a 20-character password is
  generated and printed once.
- To set your own password, pipe it in:
  `printf '%s\n' 'long passphrase' | mirrord ctl user-add admin -role admin`.
- The minimum length is 10 characters.

Then log in at `https://<panel host>/login`. An admin without TOTP goes
straight to **TOTP enrolment** (`/login/totp`):

1. Scan the QR code with an authenticator app.
2. Enter a code.

The enrolment ticket is single-use and is cancelled by any password, role,
session or TOTP change in between. If that happens, just log in again.

**More users.** Create them in the panel (Users, admin only) or with
`mirrord ctl user-add NAME -role viewer|operator|admin`.

**Change role, revoke sessions, reset password.** Use Users → the user's
actions in the panel. From the shell:

```sh
mirrord ctl passwd alice          # prompts nothing: generates and prints a new password
printf '%s\n' 'new passphrase' | mirrord ctl passwd alice
```

`passwd` revokes all of the user's sessions and **clears a login lockout**.

**TOTP reset** (lost phone):

1. Another admin opens the panel, goes to Users and chooses **Reset TOTP** for
   the user. This deletes the secret and revokes the user's sessions.
2. The user's next login goes through enrolment again.

**If the only admin lost their TOTP,** there is no ctl command for a TOTP
reset. Do this instead:

```sh
mirrord ctl user-add rescue -role admin     # prints a one-time password
```

1. Log in as `rescue` and enrol TOTP.
2. Reset the original admin's TOTP in Users.
3. Then change `rescue`'s role to viewer or revoke its sessions, so that it
   stays unused. There is no delete action; an unused account with a long
   random password is harmless.

**Login protection:**

| Rule | Limit |
|---|---|
| Failed logins per client IP | 10 per 15 min |
| Failed logins per account | 5, then the account is locked for 15 min |
| Idle session timeout | 30 min |
| Absolute session lifetime | 12 h |

An operator can unlock an account early with `mirrord ctl passwd NAME`. The
client IP comes from `X-Real-IP` set by nginx (`-ip-header`), but only on
connections from the nginx worker user (`-proxy-user`, checked with
SO_PEERCRED; install.sh sets it from `--nginx-group`). Any other process
that can reach `panel.sock` (members of group `nginx`) is treated as
127.0.0.1, so it cannot dodge the per-IP limit by inventing addresses.
Keep application runtimes such as PHP-FPM pools out of group `nginx`. With
`-listen 127.0.0.1:PORT` the header is trusted only from the addresses in
`-trusted-proxy` (default none).

## 13. Common failures

### 13.1 Volume unmounted / wrong filesystem

**Symptoms:**

- `volume_unmounted` alert;
- `ctl status` shows the volume `NOT MOUNTED`;
- mirrors on it are `broken`;
- runs fail in the preflight;
- instant mirrors on it answer **503**.

**This is the safety net working.** mirrord refuses to sync into the
directory below an unmounted mount point, so it never fills the root
filesystem.

```sh
findmnt /mnt2                                   # mounted? which device?
findmnt -no UUID /mnt2                          # compare with volumes[].uuid in mirrord.yaml
journalctl -k --since -1h | grep -i -e xfs -e ext4 -e 'I/O error'
mount /mnt2                                     # from /etc/fstab
```

- After mounting, nothing else is needed. The next volume sample (at most
  5 min later) sends `volume_recovered`, and the next scheduled runs proceed.
- To sync a mirror right away, run `mirrord ctl run <id>`.
- If the UUID changed on purpose (a new disk), update `uuid:` and run
  `ctl reload`.

### 13.2 Fetcher down

**Symptoms:**

- `fetcher_down` alert (critical) after 3 failed probes, 1 minute apart;
- the `fetcher_down: …` status warning;
- instant-mirror misses answer 502 or 504, while cached files are still
  served.

```sh
systemctl status mirrord-fetcher
journalctl -u mirrord-fetcher -o cat -n 50
ls -l /run/mirrord-fetcher/    # fetch.sock (mirrord-fetch:nginx 0660), admin.sock (0600)
```

| Cause (journal) | Fix |
|---|---|
| `admin endpoint: …` secret mode or owner | `chown mirrord-fetch:mirrord-fetch /etc/mirrord/fetcher-admin.secret; chmod 0600 …` |
| `load config: … permission denied` | YAML must be `root:mirrord 0640`, and `/etc/mirrord` `root:mirrord 0750` |
| `event log: …` | `/var/lib/mirrord/ondemand` must be `mirrord-fetch` 0750. Rerun `systemd-tmpfiles --create /etc/tmpfiles.d/mirrord.conf` |
| `listen … no such file or directory` | `/run/mirrord-fetcher` is missing: `systemd-tmpfiles --create /etc/tmpfiles.d/mirrord.conf`. |
| `listen … is in use` | Another fetcher already serves the socket. Stop it. |
| `listening on TCP` warning | `nginx.fetcher_addr` or `-admin-addr` is an ip:port. Any local user can take a free loopback port while the fetcher restarts; use the unix sockets. |
| agent: `fetcher admin socket is served by an unexpected user` | The admin socket is not served by `fetch_user`; find the process with `ss -xlp | grep mirrord-fetcher` and remove it. The secret was not sent. |
| `refusing to run as root` | Do not run it by hand as root. Use the unit. |

- The unit restarts the fetcher automatically (`Restart=always`).
- On recovery the agent logs it and sends `fetcher_recovered`.
- If only one mirror misbehaves, look for `unwritable_dirs` in the journal.
  It means directories under the root that mirrord-fetch cannot write. Fix
  them with:

  ```sh
  find <root> ! -user mirrord-fetch -exec chown mirrord-fetch:mirrord-fetch {} +
  ```

### 13.3 `nginx -t` failure

**Symptoms:** an `nginx: …` status warning after a reload or start; a
`nginx generation failed` error in the agent journal. The agent has
**restored its previous files**, so nginx keeps serving the old instant-mirror
config.

```sh
nginx -t                                   # the real error, with file:line
ls -l /etc/nginx/mirrord/
```

| Typical cause | Fix |
|---|---|
| `duplicate "log_format" name "od_hitmiss"` | The old system's `/etc/nginx/conf.d/od-logformat.conf` is still there. Remove it; mirrord's own copy is `00-od-logformat.conf`. |
| A certificate file is missing (`tls.mode: manual`, or an override in `tls.cert`) | Fix the path, or switch to `acme` until it is issued. |
| A conflicting `server_name` or listen in another vhost | Remove the old vhost for that domain. |
| An unrelated broken file elsewhere in `/etc/nginx` | Fix it. mirrord cannot reload nginx while any file is broken. |

After the fix, run `mirrord ctl reload`. Every reload regenerates and
re-tests. Never edit files in `/etc/nginx/mirrord/` by hand; the agent
overwrites every file that starts with `# managed by mirrord`.

### 13.4 Stale mirror

**Symptoms:** a `mirror_stale` alert; `stale` in `ctl status` or the panel,
with a detail text.

1. Run `mirrord ctl status` and read the health line: last success,
   consecutive failures and detail.
2. Open the last run's log (panel, or
   `/var/lib/mirrord/logs/runs/…/run-<id>.log`). Common rsync exits:

   | Exit | Meaning |
   |---|---|
   | 5, 10, 12, 30, 35 | Upstream or network problem. These are retried automatically. |
   | 23 | Partial transfer: permissions or vanished files. Read the lines above `--stats`. |
   | `@ERROR: max connections` | Upstream busy. Wait, or add a second upstream to `upstreams:`. |
   | `@ERROR: Unknown module` | The upstream changed its layout. Fix `upstreams:`. |
   | timeout (`interrupted`) | The run exceeded `timeout` (default 8 h). Raise `timeout:` for big mirrors. |

3. If the last runs succeeded but it is still stale, the **upstream itself is
   old**. Compare its own trace or Release file.
4. Check that the mirror is not paused (`PAUSED` in status). Paused mirrors
   are not scheduled.
5. Run `mirrord ctl run <id>` after fixing. The next health check, or the one
   right after the successful sync, sends `mirror_recovered`.

If upstream is down for a long time, run `mirrord ctl pause <id>`. Health is
still recorded but nothing is notified; `resume` it afterwards.

### 13.5 Instant mirror answers 507 (cache budget)

The fetcher refuses new downloads when `max_cache_mb` would be exceeded. This
also applies while a chunked body is streaming. `events.log` shows a
`fetch_fail` with status 507. Files already cached are still served.

Options:

- Raise `max_cache_mb` in ondemand.yaml (`0` means unlimited), then run
  `check-config` and `ctl reload`.
- Free space with `mirrord ctl purge <id>` (everything) or
  `mirrord ctl purge <id> <path>` (one file).
- Delete files by hand under the root. The fetcher rescans its usage every
  15 min, so space freed by hand is counted then.

A 413 is different: one file is larger than `max_file_mb`.

### 13.6 The agent does not start

`journalctl -u mirrord-agent -n 30 -o cat` shows the reason:

| Message | Fix |
|---|---|
| Config invalid | Run `mirrord check-config` and fix what it reports. |
| A missing `mirrors.yaml` | Create it. The agent does not start without it. |
| Another agent holds `/var/lib/mirrord/mirrord.db.lock` | Only one agent may run. Look for a stray `mirrord agent` process. |
| `has version N, binary knows M` | The DB comes from a newer binary. Install that binary, or restore a matching backup (§10). |

### 13.7 Panel shows "agent unreachable" or 502

- **"agent unreachable":** the agent is down (`systemctl status
  mirrord-agent`), or `/run/mirrord` is not group mirrord-panel. Fix the group
  with `systemd-tmpfiles --create /etc/tmpfiles.d/mirrord.conf`.
- **502 from nginx:** check the panel and the socket.
  - `systemctl status mirrord-panel`.
  - `/run/mirrord-panel/panel.sock` must be group `www-data` on Ubuntu
    (`nginx` on RHEL) with mode 0660. The directory is setgid; see tmpfiles.d.
