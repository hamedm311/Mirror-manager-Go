# ADR 0002 — public site content (site.yaml) and its fixes

Status: accepted (implemented in `internal/site`; example
`deploy/examples/site.yaml`).

## Context

ARCHITECTURE.md §7 moves the public site's content from the old
`etc/site-data.json` (a JS-oriented single source with an i18n dictionary,
a mirror catalogue, stats and per-mirror guides) into
`/etc/mirrord/site.yaml`, generated into static HTML by Go. It also names two
content bugs that must be fixed: Linux Mint snippets lost the `-updates`,
`-security` and `-backports` pockets, and Ubuntu was offered for arm64 although
`ubuntu-ports` is not mirrored.

## Conversion

`deploy/examples/site.yaml` is produced from the old file by the converter in
`internal/site/convert_test.go` (a test that only runs when
`MIRRORD_CONVERT_SITE_DATA` and `MIRRORD_CONVERT_OUT` are set), so it can be
regenerated from the production `site-data.json` if that differs from the
repository copy. What it does:

- **All 27 mirrors are kept** in their old order, with name, categories, logo,
  brand colours, the official Ubuntu alias, fa/en descriptions, the setup mode
  (auto: manager/distro/arches; guide: reason) and the full guide (label, kind,
  intro, every per-version block with hint, file and code, note).
- **Texts**: the old nested `i18n.fa/en` dictionaries are flattened to dotted
  keys (`hero.title1`, `mirrors.health.healthy`, …) and all 149 keys are kept,
  except the four health labels of the old state machine (see below). Keys
  needed by the new pages were added in both languages (`nav.status`,
  `langSwitch`, `about.*`, `status.*`, the new health labels).
  `RequiredTexts` lists the keys the templates use; a missing one fails
  validation.
- **Categories** become an explicit ordered list whose names come from the old
  `filters.*` texts.
- **Stats**: only the static figures (bandwidth, protocols, uptime) are
  content; the mirror count, total size and latest sync are computed at build.
- **Host name**: `https://mirror.hostbaran.com` in code blocks became `{base}`
  (and `rsync://mirror.hostbaran.com` `{rsync}`), filled from `site_url` /
  `rsync_url` of mirrord.yaml, so the file does not hard-code the domain.
- **Paths**: the old `path: /ubuntu/` is dropped; the URL path is the mirror's
  `web_name` from mirrors.yaml (or `web_name`/`id` in site.yaml for entries
  without a configured mirror). Logo query strings (`?v=2`) are dropped; the
  logos are embedded in the binary and written to `/assets/logos/`.
- `setup_version` is 2.0.0: setup.sh is a rewrite (below).

## Content fixes

1. **Linux Mint keeps -updates/-security/-backports.** The old three blocks had
   one base line each (`noble`, `jammy`, `bookworm` only), so a user who
   copied them stopped receiving security and bug-fix updates. Every block now
   carries the release, `-updates`, `-backports` and `-security` lines (LMDE:
   `-security` from `/debian-security/`), and the intro says to replace all
   lines together. The generated setup.sh does the same (deb822 with the Mint
   and the base keyring).
   The codenames were wrong too: "Mint 22 (Virginia)" (Virginia is 21.3) and
   "22.1 Wilma, 22.2 Wilhelmina, 22.3 Xia" (22 is Wilma, 22.1 Xia, 22.2 Zara).
   The blocks are now "Mint 22.x (Wilma, Xia, Zara, …)" on noble and "Mint 21.x
   (Vanessa, Vera, Victoria, Virginia)" on jammy, and the hint tells the user
   to read `VERSION_CODENAME` instead of guessing. LMDE's Mint line gained the
   `upstream import backport` components it really has.
2. **Ubuntu arm64 is not offered.** `ubuntu` setup arches were
   `[x86_64, aarch64]`, but arm64 (and armhf) packages live in the separate
   `ubuntu-ports` archive, which this mirror does not carry (it is not among
   the 27 mirrors). Arches are now `[x86_64]`; setup.sh refuses ubuntu and
   linuxmint on other architectures with a message naming ports.ubuntu.com;
   the Ubuntu guide note says so in both languages. If `ubuntu-ports` is ever
   mirrored, add it as its own entry (distro handler + path) instead.
3. **Health labels.** The old labels `healthy_nochange`, `syncing_lag`,
   `stale_broken`, `failed_mount` described the old state machine (and its
   "healthy because nothing changed" inflation). They are replaced by the
   ARCHITECTURE states `healthy`, `lagging`, `stale`, `broken`, `unknown`,
   plus `paused`, `disabled` and `unmanaged` ("not monitored": an entry served
   from the webroot that mirrord does not sync, e.g. alpine, openbsd,
   mxlinux, windows-iso in the current configuration).
4. **Raspbian block titles** said "Raspberry Pi OS on Bookworm/Trixie" while the
   intro explains that Raspbian is not Raspberry Pi OS; they are now
   "Raspbian 12 (Bookworm)" / "Raspbian 13 (Trixie)".

## mirrors.json compatibility

Same top-level shape as the old `publicsite.render_json`: `generated` (unix
seconds), `rsync_base`, `https_base`, `live` keyed by **web name** with
`name, size_bytes, size_files, last_success, health, status`. Differences
in values only: `last_success` is an integer (the old one was a float with
`.0`), `health` uses the new state names (fix 3), `status` is
`active|syncing|paused|disabled`. Only mirrors managed by mirrord (and
published over HTTPS) appear in `live`; the richer per-mirror data, including
the 30-day strip, is in `/status.json`.

## setup.sh

A rewrite (≈350 lines instead of 1881). It detects the distribution from
`/etc/os-release` (or takes `--repo NAME` for add-on repositories such as
`epel` and `cloudlinux-swng`), checks that the mirror carries that
distribution and architecture, and writes exactly one repository file per
package manager:

- apt: a deb822 `.sources` file with `Signed-By:` the distribution keyring
  (it must exist; the script never fetches keys), and the old one-line list it
  replaces (`sources.list`, `official-package-repositories.list`, `mx.list`) is
  commented out;
- dnf: `/etc/yum.repos.d/mirrord-<distro>.repo` with `gpgcheck=1` and
  `priority=1` (the stock repo files are left alone, as the old script did;
  priority makes dnf take packages from the mirror);
- pacman: the mirror's `Server =` line first in `/etc/pacman.d/mirrorlist`,
  the other servers kept after it as fallback;
- apk: `/etc/apk/repositories` with `main` and `community` of the running
  branch.

Every file it touches is backed up **once** under
`/var/backups/mirrord-setup/<path>` (or marked as newly created); `--restore`
puts the originals back and removes created files; `--dry-run` prints the
files it would write and changes nothing. `ROOT=` prefixes every path (tests,
chroots). The site publishes `setup.sh.sha256`, and `setup.sh.minisig` when
`site.sign_key` is set and `minisign` is installed (otherwise a warning; the
build does not fail). Unlike the old script there are no network preflight
checks, no xattr/ACL transactions and no multi-mirror plans.

## Other decisions made while implementing §7 and §6 generation

- **Shadow mode generates nothing**: with `shadow: true` the agent does not
  write the webroot, the rsyncd file or nginx vhosts (the old system still owns
  them during the migration). `mirrord site build` always builds.
- **Webroot safety**: the site writes only `index.html`, `about/`, `status/`,
  `en/`, `assets/`, the JSON files, `robots.txt`, `sitemap.xml` and
  `setup.sh*`; a mirror whose web name equals one of them is a build error;
  every directory written must be a real directory below the webroot; a
  `<web_name>` symlink to the mirror path is created only when nothing exists
  under that name.
- **rsyncd**: the generated file holds modules only (global settings stay in
  `/etc/rsyncd.conf`, which includes `/etc/rsyncd.d/*.conf`); it is written
  only when `rsyncd.enabled` is true, and rsyncd gets SIGHUP only when the
  content changed and the pid file holds a sane pid.
- **nginx**: the log format lives in `<conf_dir>/00-od-logformat.conf` so it
  sorts before the vhosts; the ACME webroot is `/var/www/mirrord-acme`; in acme
  TLS mode `listen 443 ssl` is added only once the certificate files exist
  (default acme.sh layout `/etc/nginx/ssl/<domain>_EC256/`), manual mode always
  adds it. Only files whose first line is `# managed by mirrord` are rewritten
  or removed.
