# ADR 0001 — rsync profiles and the 22 old tasks

Status: accepted (implemented in `internal/config/profiles.go`, golden test
`internal/config/profiles_test.go`).

## Context

ARCHITECTURE.md §2 says rsync flags are never free text: a mirror picks a
compiled-in profile. It names three rsync profiles (`rsync-archive`,
`rsync-iso`, `rsync-plain`) plus `script`, and says the exact flag sets must be
derived from the old system, with any mismatch documented here.

## Where the old flags come from

The old manager stored the cron flags verbatim (`seed.import_crontab` →
`sync_tasks.flags_json`, with only `--stats` removed) and built argv with
`adapters/rsync.py:build_argv`:
`/usr/bin/rsync [--exclude=X]… <flags> --stats [--bwlimit=N] <source> <dest without trailing />`.

The real crontab backup (`/opt/mirror-manager/backups/crontab.root.*`) and the
production DB are **not in the repo**. The flags were recovered from:

- 12 tasks: the verbatim cron lines in the old `tests/test_import_cron.py`
  (`REAL`, "faithful sample of the real crontab") — marked `[fixture]`;
- 10 tasks: `docs/04-migration.md` §3 and `docs/INVENTORY.md`, which quote the
  flags of each group and say "same as debian/arch/cloudlinux" for the rest —
  marked `[docs]`.

The reconstructed crontab is `internal/config/testdata/legacy_crontab.txt`;
`testdata/legacy_argv.json` is the old argv for each task, produced by the
**old Python code itself** (`gen_legacy_argv.py` runs `seed.parse_crontab` and
`adapters.rsync.build_argv`).

Gap: for the `[docs]` tasks the flags are "same as" statements, not quoted
lines. If production differs, regenerate the golden from the real crontab
backup and re-run the test. One known inconsistency: the old fixture writes
FreeBSD's source as `rsync://ftp.se.freebsd.org::FreeBSD`, which rsync cannot
parse. INVENTORY.md, which was written from the live crontab, has
`ftp.se.freebsd.org::FreeBSD`, so that form was used.

## Decision: profiles

The old crontab uses five different flag groups. None of them equals the
ARCHITECTURE profiles (for example, `-v`, `-S`, `--numeric-ids`, `--partial`
and `-a`, which includes owner/group, are not in them). Switching to those
profiles during the migration would change ownership handling, sparse files,
partial-file behaviour and symlink handling on 20 production mirrors. So:

- The three ARCHITECTURE profiles are kept **exactly as specified**, as the
  recommended profiles for new mirrors.
- Five `legacy-*` profiles reproduce the old groups byte for byte:

| profile | fixed flags (delete token in the middle) | default delete | tasks |
|---|---|---|---|
| `legacy-rhel` | `-rlptvSH` · `--delete-delay` · `--delay-updates` | delay | almalinux, epel (+ exclude `.~tmp~`) |
| `legacy-cloudlinux` | `-avH --numeric-ids --safe-links` · `--delete-delay` · `--delay-updates` | delay | cloudlinux, cloudlinux-swng, plesk-linux, plesk-win |
| `legacy-mariadb` | `-a --partial` · `--delete-after` · `--delay-updates` | after | mariadb |
| `legacy-debian` | `-avH --numeric-ids --partial` · `--delete-after` · `--delay-updates` | after | debian, debian-security, debian-cd, linuxmint, linuxmint-iso, raspbian, manjaro, freebsd, gentoo, gentoo-portage |
| `legacy-arch` | `-v --perms --recursive --times --links --hard-links --partial` · `--delete-after` · `--delay-updates` | after | archlinux, kali, kali-images |
| `rsync-archive` | `-rlptH --safe-links` · `--delete-delay` · `--delay-updates` | delay | (new mirrors) |
| `rsync-iso` | `-rlptH --safe-links` · `--delete-after` | after | (new mirrors) |
| `rsync-plain` | `-rlpt` · `--delete` | during | (new mirrors) |
| `script` | runs the allow-listed script directly | — | ubuntu, ubuntu-releases |

Moving a mirror from `legacy-*` to an ARCHITECTURE profile is a later,
per-mirror decision, made once mirrord is in production.

Argv order (`Mirror.Argv`):
`<rsync_bin> [--exclude=X]… [--exclude=/<trace>] HardenFlags(<flags>) <delete> <tail> SafetyFlags(<flags>) --timeout=<io_timeout> [--bwlimit=<KiB>] --stats <upstream> <path>/`

The table's "fixed flags" are the profile's identity (import-legacy matches
the old `flags_json` against them); the argv gets them through `HardenFlags`
and `SafetyFlags` (D6, D7 below). For example `legacy-debian` runs
`-rlptvH --numeric-ids --partial --delete-after --delay-updates --safe-links --chmod=ug-s --timeout=600`.

## Intentional differences from the old argv (per task)

D6 applies to every task except ubuntu and ubuntu-releases, D7 to every task
whose old flags contain `-a` (see D7).

| id | D1 | D2 | D3 | D4 | D5 | old source → new |
|---|---|---|---|---|---|---|
| ubuntu | | | | | ✓ | script `/root/archive.sh` |
| ubuntu-releases | | | | | ✓ | script `/root/releases.sh` |
| almalinux | ✓ | ✓ | | | | |
| epel | ✓ | ✓ | | | | |
| cloudlinux | ✓ | ✓ | | | | |
| cloudlinux-swng | ✓ | ✓ | | | | |
| plesk-linux | ✓ | ✓ | | | | |
| plesk-win | ✓ | ✓ | | | | |
| mariadb | ✓ | ✓ | ✓ | | | `mirror.netcologne.de::mariadb` |
| debian | ✓ | | | ✓ | | |
| debian-security | ✓ | | | | | |
| debian-cd | ✓ | | | | | |
| linuxmint | ✓ | | ✓ | | | `rsync-packages.linuxmint.com::packages` |
| linuxmint-iso | ✓ | | ✓ | | | `pub.linuxmint.com::pub` |
| raspbian | ✓ | | ✓ | | | `archive.raspbian.org::archive` |
| manjaro | ✓ | | ✓ | | | `ftp.halifax.rwth-aachen.de::manjaro` |
| freebsd | ✓ | | ✓ | | | `ftp.se.freebsd.org::FreeBSD` |
| gentoo | ✓ | | ✓ | | | `ftp.fau.de::gentoo` |
| gentoo-portage | ✓ | | ✓ | | | `ftp.fau.de::gentoo-portage` |
| archlinux | ✓ | ✓ | | | | |
| kali | ✓ | ✓ | ✓ | | | `mirror.netcologne.de::kali` |
| kali-images | ✓ | ✓ | ✓ | | | `mirror.netcologne.de::kali-images` |

- **D1 — destination trailing slash.** The old code stripped the slash
  (`/mnt2/debian`); mirrord passes `/mnt2/debian/`, as ARCHITECTURE specifies.
  This does not change what rsync does, because the destination is always a
  directory.
- **D2 — `--timeout=600` is always passed.** Only the debian group had it in
  cron. Without it, an upstream that stalls blocks the mirror's lock forever.
  The value comes from `io_timeout` (default 600 s).
- **D3 — `host::module` written as `rsync://host/module`.** The upstream regex
  in ARCHITECTURE §2 allows only `rsync://` URLs. rsync documents the two
  forms as equivalent ways to reach the same daemon module. No trailing slash
  is added, so the source path is exactly the old one.
- **D4 — trace auto-exclude.** For a mirror with a trace file,
  `--exclude=/<trace.file>` is added. The old cron wrote
  `project/trace/mirror.hostbaran.com` *after* rsync, so `--delete-after`
  removed it at every run until the `date -u >` rewrote it. The exclude keeps
  it in place during the sync.
- **D5 — scripts are executed directly.** The old adapter ran
  `/bin/sh <script>`. mirrord executes the script with its own shebang
  (ARCHITECTURE §2), in its own process group, after the same preflight as
  rsync. **Operator action:** `/root/archive.sh` and `/root/releases.sh` must
  be executable and start with a shebang. If they rely on being run by `sh`,
  the first line must be `#!/bin/sh`.

- **D6 — `--safe-links` and `--chmod=ug-s` on every rsync profile.**
  Added after the profile tail (`--safe-links` only when the flags do not
  have it already: cloudlinux/plesk and the ARCHITECTURE profiles). The
  agent syncs as root and nginx follows symlinks (the webroot's mirror
  entries are symlinks into the volumes, so `disable_symlinks` cannot be
  used, and `if_not_owner` does not help when everything is root-owned).
  Without `--safe-links` a hostile or compromised upstream could publish
  `x -> /etc` and nginx would serve and list any file its workers can read.
  `--safe-links` drops only links that point outside the transferred tree;
  relative links inside a distribution tree are kept. `--chmod=ug-s` makes
  sure no setuid/setgid bit from upstream reaches a root-owned file on a
  volume (where any local user could run it). Applies to all 20 rsync tasks.
- **D7 — `-a` reduced to `-rlpt`.** `-a` is `-rlptgoD`: as root (and with
  `--numeric-ids`) it keeps upstream uids including 0 and creates device and
  special files. A public mirror needs neither. `HardenFlags` expands `a` to
  `rlpt` and drops `o`, `g`, `D` (and `--archive/--owner/--group/--devices/--specials`):
  `-avH` → `-rlptvH`, `-a` → `-rlpt`. Applies to cloudlinux, cloudlinux-swng,
  plesk-linux, plesk-win, mariadb and the ten `legacy-debian` tasks.
  Existing files keep the owner the old cron gave them; new files are owned
  by root. `--numeric-ids` stays (it no longer has an effect).

D6 and D7 deliberately break the "byte for byte" rule above: they change
what a hostile upstream can do to the host, not how a well-behaved tree is
mirrored. `migrate plan` lists them as expected differences. The volumes
should also be mounted `nosuid,nodev` (RUNBOOK §8; `cutover-check` warns).

Not argv but behaviour, recorded by the importer as warnings:

- The old shell-script adapter deleted a stale
  `Archive-Update-in-Progress-ubuntu.hostbaran.com` marker after the run.
  mirrord does not do this, so the script must clean up its own marker.
- `--stats` was already added by the old `build_argv`; it is unchanged.

## Consequences

- `go test ./internal/config` fails on any argv change for the 22 tasks that
  is not listed above (D1–D7; `TestHardening` checks D6/D7 on every profile).
- `deploy/examples/mirrors.yaml` holds the 22 tasks with these profiles, and
  `mirrord check-config` prints their argv.
- `mirrord import-legacy` picks the profile by exact match of the old
  `flags_json`. Unknown flag sets become `rsync-archive` + `enabled: false` +
  a warning, so they are never silently changed.

## Addendum (2026-12-03): findings from the first production import

The real old DB differs from the reconstructed crontab:

- **Two more flag sets** used by the old manager: `-rlptvSH --partial` with
  `--delete-after` (mariadb), and `-rlptvSH --partial … --delay-updates`
  with `--delete-after` or `--delete-delay` (debian-security, debian-cd,
  freebsd, gentoo, gentoo-portage, alpine, mxlinux, mxlinux-iso). They are
  the profiles `legacy-partial` and `legacy-partial-delay`, with the same
  flag order as before (flags, delete, `--delay-updates`).
- **`trace_file_rel` was a sentinel, not a trace.** The old worker used it as
  the health sentinel *and* overwrote it with `date -u` after every
  successful sync. On production it names upstream files (`dists/wilma/Release`,
  `ls-lR.gz`, `project/trace/master`, `TIME`, `products.inf3`, …), so the old
  system replaced real upstream metadata with a date line until the next
  sync. The importer now keeps it as a trace only for `<…>/trace/<FQDN>`;
  anything else becomes `health.sentinel` only, and mirrord never writes it.
- **`health.kind: generic` no longer needs a sentinel**: without one it
  searches the old fallback file set (Release, repomd.xml, SHA256SUMS,
  sha256sum.txt, ls-lR.gz, MANIFEST, *.db, last-updated, lastupdate, TIMESTAMP).
- **Instant mirrors with an `http://` origin** are accepted when
  `insecure_tls: true`, which is how the old `allow_insecure_origin` behaved.
