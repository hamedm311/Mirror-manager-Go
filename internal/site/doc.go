// Package site generates the public website of the mirror and the rsyncd
// module file (ARCHITECTURE.md §7).
//
// Content (descriptions, setup snippets per distro version, categories,
// logos, fa/en texts) comes from /etc/mirrord/site.yaml (Data, converted
// from the old etc/site-data.json, see docs/adr/0002-site-content.md);
// runtime state (health, last sync, size, the 30-day freshness strip) comes
// from the database (LiveFromStore). Build renders with html/template into
// the webroot:
//
//	/index.html, /en/index.html                 searchable mirror list
//	/about/<id>/index.html (+ /en/…)            URLs, health, setup snippets
//	/status/index.html (+ /en/…), /status.json  per-mirror health table
//	/mirrors.json                               old shape: generated, rsync_base, https_base, live{}
//	/robots.txt, /sitemap.xml, /assets/…        css (light/dark), tiny js, logos
//	/setup.sh, /setup.sh.sha256 [, .minisig]    repository setup script
//
// Persian is the default language (RTL, at "/"), English lives under /en/.
// Pages work without JavaScript; site.js only adds search filtering and copy
// buttons. Every file is written atomically (temp + rename) and only when
// its content changed. Mirror paths such as /ubuntu/ are the data
// directories themselves (symlinks from the webroot): the build never writes
// through a symlink, never uses a mirror's web name for its own files, and
// creates a missing <web_name> → mirror path symlink only when nothing
// exists under that name.
//
// setup.sh (RenderSetup) is a small POSIX sh script that writes one
// repository file per package manager (apt deb822 with the distro keyring
// as Signed-By, dnf .repo with gpgcheck=1, pacman mirrorlist line, apk
// repositories), backs the originals up once and supports --dry-run and
// --restore. A minisign signature is produced when site.sign_key is set and
// minisign is installed.
//
// RenderRsyncd / ApplyRsyncd generate /etc/rsyncd.d/mirrord.conf (one
// read-only module per mirror with publish.rsync_module, strictly validated
// values), write it atomically only when it changed and then SIGHUP rsyncd.
package site
