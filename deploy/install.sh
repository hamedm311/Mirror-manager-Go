#!/usr/bin/env bash
# install.sh — install or update mirrord on a Debian/Ubuntu or RHEL-family host (idempotent).
#
# It installs a PREBUILT binary (it never builds), the systemd units, the
# sysusers.d/tmpfiles.d/logrotate.d files and the nginx samples, creates the
# users and directories with the owners/modes the code expects, prepares
# /etc/mirrord without ever overwriting an existing config file, and
# generates the fetcher's admin secret if it is missing. It never touches
# the live nginx configuration, cron, the webroot or the volumes, and it
# never enables or starts a service unless --enable is given.
#
# Usage: see usage() below or run with --help.
#
# Uninstall (keeps every byte of data — DB, run logs, config, webroot,
# volumes, instant-mirror caches):
#   systemctl disable --now mirrord-panel mirrord-fetcher mirrord-agent
#   rm -f /etc/systemd/system/mirrord-{agent,panel,fetcher}.service \
#         /etc/logrotate.d/mirrord /etc/nginx/conf.d/mirrord-*.conf \
#         /usr/local/bin/mirrord
#   rm -rf /usr/local/share/mirrord
#   systemctl daemon-reload && nginx -t && systemctl reload nginx
#   # optional, only after the above: /etc/sysusers.d/mirrord.conf,
#   # /etc/tmpfiles.d/mirrord.conf (users and data directories stay).
#   # Remove the generated vhosts in /etc/nginx/mirrord yourself if the
#   # instant mirrors go away too (then reload nginx).
set -euo pipefail

PROG=${0##*/}
SRC=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)   # the deploy/ directory
REPO=$(cd -- "$SRC/.." && pwd)

BIN=""
DESTDIR=${DESTDIR:-}
DRY_RUN=0
ENABLE=0
NGINX_GROUP=""  # empty = detect from os-release (www-data on Debian/Ubuntu, nginx elsewhere)

# Names and paths: the defaults of internal/config (load.go) and cmd/mirrord;
# deploy/deploy_test.go keeps the unit/sysusers/tmpfiles files in sync with
# them. Change mirrord.yaml AND these files together if you override them.
PANEL_USER=mirrord-panel
FETCH_USER=mirrord-fetch
CONFIG_GROUP=mirrord
CONFIG_DIR=/etc/mirrord
STATE_DIR=/var/lib/mirrord
UNITS=(mirrord-agent mirrord-fetcher mirrord-panel)

usage() {
	cat <<'EOF'
install.sh — install or update mirrord (idempotent)

  --binary PATH       prebuilt mirrord binary to install (required)
  --destdir DIR       install below DIR (packaging/tests): no users, no
                      ownership changes, no systemctl; also $DESTDIR
  --dry-run           print every change instead of making it
  --enable            after installing, validate the config and
                      `systemctl enable --now` the three services
                      (without it nothing is enabled or started)
  --nginx-group NAME  group of the nginx workers (default: www-data on Debian/Ubuntu, else nginx)
  -h, --help          this text

Installs: /usr/local/bin/mirrord, /etc/systemd/system/mirrord-*.service,
/etc/sysusers.d/mirrord.conf, /etc/tmpfiles.d/mirrord.conf,
/etc/logrotate.d/mirrord, /usr/local/share/mirrord/{nginx,examples}/.
Existing files in /etc/mirrord are never overwritten.

Uninstall: systemctl disable --now mirrord-panel mirrord-fetcher mirrord-agent;
remove the units, /etc/logrotate.d/mirrord, /usr/local/bin/mirrord and
/usr/local/share/mirrord; daemon-reload. Data (/var/lib/mirrord, /etc/mirrord,
webroot, volumes, caches) is never deleted by this script or that procedure.
EOF
}

die()  { printf '%s: error: %s\n' "$PROG" "$*" >&2; exit 1; }
warn() { printf '  ! %s\n' "$*" >&2; }
say()  { printf '%s\n' "$*"; }
step() { printf '\n== %s ==\n' "$*"; }

while [ $# -gt 0 ]; do
	case $1 in
	--binary)      BIN=${2:?--binary needs a path}; shift 2 ;;
	--binary=*)    BIN=${1#*=}; shift ;;
	--destdir)     DESTDIR=${2:?--destdir needs a directory}; shift 2 ;;
	--destdir=*)   DESTDIR=${1#*=}; shift ;;
	--dry-run)     DRY_RUN=1; shift ;;
	--enable)      ENABLE=1; shift ;;
	--nginx-group) NGINX_GROUP=${2:?--nginx-group needs a name}; shift 2 ;;
	--nginx-group=*) NGINX_GROUP=${1#*=}; shift ;;
	-h|--help)     usage; exit 0 ;;
	*)             usage >&2; die "unknown option: $1" ;;
	esac
done

[ -n "$BIN" ] || { usage >&2; die "--binary is required (this script builds nothing)"; }
[ -f "$BIN" ] && [ -x "$BIN" ] || die "--binary $BIN is not an executable file"
if [ -z "$NGINX_GROUP" ]; then
	# Debian/Ubuntu run the nginx workers as www-data; RHEL-family as nginx.
	# MIRRORD_OS_RELEASE lets the tests point at a fake os-release.
	OS_RELEASE=${MIRRORD_OS_RELEASE:-/etc/os-release}
	NGINX_GROUP=nginx
	if [ -r "$OS_RELEASE" ]; then
		os_ids=$(. "$OS_RELEASE" >/dev/null 2>&1; printf '%s %s' "${ID:-}" "${ID_LIKE:-}")
		case " $os_ids " in *" debian "*|*" ubuntu "*) NGINX_GROUP=www-data ;; esac
	fi
	echo "nginx worker group: $NGINX_GROUP (detected; override with --nginx-group)"
fi
case $NGINX_GROUP in
	''|*[!a-z0-9_-]*) die "--nginx-group $NGINX_GROUP is not a valid group name" ;;
esac
if [ -n "$DESTDIR" ]; then
	case $DESTDIR in /*) ;; *) die "--destdir must be absolute: $DESTDIR" ;; esac
	DESTDIR=${DESTDIR%/}
	[ -n "$DESTDIR" ] || die "--destdir / is not a staging directory; omit it for a live install"
	[ "$ENABLE" = 0 ] || die "--enable makes no sense with --destdir"
fi
D=$DESTDIR
LIVE=0; [ -z "$D" ] && LIVE=1
if [ "$LIVE" = 1 ] && [ "$DRY_RUN" = 0 ] && [ "$(id -u)" -ne 0 ]; then
	die "a live install must run as root (try --dry-run or --destdir)"
fi
for f in systemd/mirrord-agent.service systemd/mirrord-panel.service systemd/mirrord-fetcher.service \
	sysusers.d/mirrord.conf tmpfiles.d/mirrord.conf logrotate.d/mirrord \
	nginx/mirrord-site.conf nginx/mirrord-panel.conf nginx/mirrord-ondemand.conf \
	examples/mirrord.yaml examples/site.yaml; do
	[ -f "$SRC/$f" ] || die "missing $SRC/$f (run from a mirrord checkout's deploy/ directory)"
done

WORK=$(mktemp -d)
trap 'rm -rf -- "$WORK"' EXIT
CHANGED=0

# ---- helpers -----------------------------------------------------------------

# run CMD...: execute, or print it in --dry-run.
run() {
	if [ "$DRY_RUN" = 1 ]; then
		printf '  [dry-run]'; printf ' %q' "$@"; printf '\n'
	else
		"$@"
	fi
}

# own OWNER:GROUP PATH...: chown on a live install only (a DESTDIR staging
# tree has no such users; the package or the operator sets ownership).
own() {
	local spec=$1; shift
	if [ "$LIVE" = 1 ]; then
		run chown -h "$spec" "$@"
	else
		say "  (destdir) would chown $spec $*"
	fi
}

# install_file MODE SRC DST: install SRC at DST if missing or different.
install_file() {
	local mode=$1 src=$2 dst=$3
	if [ -f "$dst" ] && cmp -s "$src" "$dst"; then
		if [ "$(stat -c %a "$dst")" != "${mode#0}" ]; then
			run chmod "$mode" "$dst"
		fi
		say "  unchanged  $dst"
		return 0
	fi
	run install -D -m "$mode" "$src" "$dst"
	say "  installed  $dst"
	CHANGED=1
}

# ensure_dir MODE OWNER:GROUP DIR: create DIR if missing, then fix mode/owner.
ensure_dir() {
	local mode=$1 spec=$2 dir=$3
	if [ ! -d "$dir" ]; then
		run install -d -m "$mode" "$dir"
		say "  created    $dir ($mode $spec)"
	else
		run chmod "0$mode" "$dir"
		say "  exists     $dir ($mode $spec)"
	fi
	own "$spec" "$dir"
}

# ---- 1. binary ---------------------------------------------------------------
step "binary"
ver=$("$BIN" version 2>/dev/null || true)
say "  source     $BIN (${ver:-version unknown})"
install_file 0755 "$BIN" "$D/usr/local/bin/mirrord"

# ---- 2. systemd units, sysusers, tmpfiles, logrotate -------------------------
step "systemd units and system files"
# The panel trusts X-Real-IP only from the nginx worker user (-proxy-user,
# assumed to share the group's name: nginx on RHEL, www-data on Debian/Ubuntu).
for u in "${UNITS[@]}"; do
	sed "s|-proxy-user nginx |-proxy-user $NGINX_GROUP |" "$SRC/systemd/$u.service" >"$WORK/$u.service"
	install_file 0644 "$WORK/$u.service" "$D/etc/systemd/system/$u.service"
done
install_file 0644 "$SRC/sysusers.d/mirrord.conf" "$D/etc/sysusers.d/mirrord.conf"
# tmpfiles: the panel and fetcher socket directories belong to the nginx workers' group.
sed -E "s#^(d[[:space:]]+/run/mirrord-(panel|fetcher)[[:space:]]+[0-7]+[[:space:]]+[^[:space:]]+[[:space:]]+)nginx([[:space:]])#\1$NGINX_GROUP\3#" \
	"$SRC/tmpfiles.d/mirrord.conf" >"$WORK/tmpfiles.conf"
install_file 0644 "$WORK/tmpfiles.conf" "$D/etc/tmpfiles.d/mirrord.conf"
# (the nginx worker user is assumed to share the group's name: nginx on RHEL, www-data on Debian/Ubuntu)
sed "s|create 0640 nginx root|create 0640 $NGINX_GROUP root|" "$SRC/logrotate.d/mirrord" >"$WORK/logrotate"
install_file 0644 "$WORK/logrotate" "$D/etc/logrotate.d/mirrord"

step "samples and documentation (/usr/local/share/mirrord)"
for f in mirrord-site.conf mirrord-panel.conf mirrord-ondemand.conf; do
	install_file 0644 "$SRC/nginx/$f" "$D/usr/local/share/mirrord/nginx/$f"
done
for f in "$SRC"/examples/*.yaml; do
	install_file 0644 "$f" "$D/usr/local/share/mirrord/examples/${f##*/}"
done
if [ -f "$REPO/docs/ARCHITECTURE.md" ]; then
	install_file 0644 "$REPO/docs/ARCHITECTURE.md" "$D/usr/local/share/mirrord/ARCHITECTURE.md"
fi

# ---- 3. users and directories ------------------------------------------------
step "users and directories"
if [ "$LIVE" = 1 ]; then
	if ! getent group "$NGINX_GROUP" >/dev/null; then
		warn "group $NGINX_GROUP does not exist (is nginx installed?); /run/mirrord-panel will fail in tmpfiles — install nginx or pass --nginx-group"
	fi
	run systemd-sysusers "$D/etc/sysusers.d/mirrord.conf"
	run systemd-tmpfiles --create "$D/etc/tmpfiles.d/mirrord.conf"
else
	# Staging tree: create the tmpfiles.d directories with their modes only.
	while read -r type path mode _; do
		case $type in d) ;; *) continue ;; esac
		[ -d "$D$path" ] || { run install -d -m "$mode" "$D$path"; say "  created    $D$path ($mode)"; }
		# exact mode: a leading 0 more clears a setgid bit inherited from a
		# setgid parent (GNU chmod keeps it on directories otherwise)
		run chmod "0$mode" "$D$path"
	done < <(grep -E '^d[[:space:]]' "$WORK/tmpfiles.conf")
	say "  (destdir) users from sysusers.d and the state_dir ACL are applied on the target by systemd-sysusers/systemd-tmpfiles"
fi

# ---- 4. /etc/mirrord ---------------------------------------------------------
step "configuration ($CONFIG_DIR)"
C=$D$CONFIG_DIR
# root:mirrord 0750 — the panel and the fetcher (group mirrord) read the YAML.
ensure_dir 0750 "root:$CONFIG_GROUP" "$C"
# Notification secrets (token_file, password_file, sign_key): root only.
ensure_dir 0700 root:root "$C/secrets"
# Allow-listed sync scripts run as root by the agent: root only.
ensure_dir 0700 root:root "$C/scripts"

declare -A NEWCFG=()
for f in mirrord.yaml site.yaml; do
	if [ -e "$C/$f" ] || [ -L "$C/$f" ]; then
		say "  kept       $C/$f (existing config is never overwritten)"
	else
		run install -m 0640 "$SRC/examples/$f" "$C/$f"
		NEWCFG[$f]=1
		say "  created    $C/$f from the example (review it; mirrord.yaml starts in shadow mode)"
	fi
done
# Owner/mode of the config files (content untouched): readable by the panel
# and the fetcher through group mirrord, writable by root only.
for f in mirrord.yaml mirrors.yaml ondemand.yaml site.yaml; do
	p=$C/$f
	if [ -L "$p" ]; then
		warn "$p is a symlink; leaving its owner/mode alone"
	elif [ -f "$p" ] || [ -n "${NEWCFG[$f]:-}" ]; then
		run chmod 0640 "$p"
		own "root:$CONFIG_GROUP" "$p"
	fi
done
[ -e "$C/mirrors.yaml" ] || say "  missing    $C/mirrors.yaml — create it (see next steps); the agent does not start without it"

# Fetcher admin secret: 0600, owned by the fetch user (the fetcher refuses
# group/other bits); the root agent reads it for purge/reload.
S=$C/fetcher-admin.secret
if [ -e "$S" ] || [ -L "$S" ]; then
	[ -L "$S" ] && die "$S is a symlink; refusing to use it as a secret"
	say "  kept       $S"
else
	if [ "$DRY_RUN" = 1 ]; then
		say "  [dry-run] generate 32 random bytes (hex) into $S (0600)"
	else
		(umask 077 && head -c 32 /dev/urandom | od -An -vtx1 | tr -d ' \n' >"$S" && printf '\n' >>"$S")
		say "  created    $S (random, 64 hex chars)"
	fi
fi
run chmod 0600 "$S"
own "$FETCH_USER:$FETCH_USER" "$S"
for s in "$C"/secrets/*; do
	[ -f "$s" ] || continue
	if [ $(( 0$(stat -c %a "$s") & 077 )) -ne 0 ]; then
		warn "$s is accessible by group/others; the agent refuses secrets that are not 0600 (chmod 0600 $s)"
	fi
done

# ---- 5. state: DB group for the panel, ondemand dir for the fetcher -----------
step "state ($STATE_DIR)"
SD=$D$STATE_DIR
# tmpfiles made state_dir setgid mirrord-panel; files created before that
# (an existing DB, old run logs) get the group here. 0640 = panel read-only.
for f in "$SD/mirrord.db" "$SD/mirrord.db-wal" "$SD/mirrord.db-shm"; do
	[ -f "$f" ] || continue
	run chmod 0640 "$f"
	own "root:$PANEL_USER" "$f"
done
if [ -d "$SD/logs" ] && [ "$LIVE" = 1 ]; then
	run chgrp -R "$PANEL_USER" "$SD/logs"
	run find "$SD/logs" -type d -exec chmod 2750 {} +
fi
# The fetcher writes events.log here; a file left by an older root-run
# fetcher would be refused by the agent's ingest (owner check).
if [ -d "$SD/ondemand" ]; then
	for f in "$SD"/ondemand/events.log*; do
		[ -f "$f" ] || continue
		own "$FETCH_USER:$FETCH_USER" "$f"
	done
fi

# ---- 6. systemd --------------------------------------------------------------
step "systemd"
if [ "$LIVE" = 0 ]; then
	say "  (destdir) no systemctl calls"
else
	run systemctl daemon-reload
	if [ "$DRY_RUN" = 0 ]; then
		systemd-analyze verify "${UNITS[@]/%/.service}" 2>&1 | sed 's/^/  verify: /' || true
	fi
	if [ "$ENABLE" = 1 ]; then
		if [ "$DRY_RUN" = 0 ] && ! /usr/local/bin/mirrord check-config -dir "$CONFIG_DIR" >/dev/null; then
			die "config in $CONFIG_DIR is invalid (mirrord check-config -dir $CONFIG_DIR); not enabling the services"
		fi
		run systemctl enable --now "${UNITS[@]/%/.service}"
	else
		say "  not enabled/started (pass --enable, or see next steps)"
		if [ "$CHANGED" = 1 ] && [ "$DRY_RUN" = 0 ]; then
			for u in "${UNITS[@]}"; do
				if systemctl is-active --quiet "$u"; then
					say "  $u is running an older install: restart it when convenient (the agent interrupts running syncs on stop)"
				fi
			done
		fi
	fi
fi

# ---- next steps --------------------------------------------------------------
cat <<EOF

== next steps ==
 1. Config: review $CONFIG_DIR/mirrord.yaml (volumes + uuid, site_url,
    shadow: true while cron still owns the syncs) and create mirrors.yaml /
    ondemand.yaml, e.g. from the old DB:
      mirrord import-legacy --db /opt/mirror-manager/var/db/mirror-manager.db --out /root/mirrord-import
      install -m 0640 -o root -g $CONFIG_GROUP /root/mirrord-import/{mirrors,ondemand}.yaml $CONFIG_DIR/
    then: mirrord check-config -dir $CONFIG_DIR
 2. Instant mirrors: each root must be owned by $FETCH_USER
      chown -R $FETCH_USER: <root>   (for every root in ondemand.yaml)
 3. nginx (nothing was changed in /etc/nginx/conf.d):
      cp /usr/local/share/mirrord/nginx/mirrord-ondemand.conf /etc/nginx/conf.d/
      cp /usr/local/share/mirrord/nginx/mirrord-panel.conf    /etc/nginx/conf.d/   # EDIT the allow-list + names
      # mirrord-site.conf replaces the old public-site vhost: switch only when ready
      nginx -t && systemctl reload nginx
    rsyncd: add "&include /etc/rsyncd.d" to /etc/rsyncd.conf if rsyncd.enabled.
 4. Start: systemctl enable --now mirrord-agent mirrord-fetcher mirrord-panel
    (or rerun with --enable), then: mirrord ctl status
 5. First admin: mirrord ctl user-add admin -role admin
Uninstall (keeps all data): see the header of this script or --help.
EOF
if [ "$DRY_RUN" = 1 ]; then say "(dry-run: nothing was changed)"; fi
