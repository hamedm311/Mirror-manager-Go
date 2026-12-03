#!/usr/bin/env bash
# setup-production.sh — guided installation of mirrord on the production
# mirror host (Ubuntu 24.04), next to the running old mirror-manager.
#
# It automates phase 0 and phase 1 of docs/MIGRATION.md:
#
#   preflight   read-only checks of the host, the old system, volumes, scripts
#   backup      back up crontab, nginx, rsyncd.conf, old DB, scripts, webroot listing
#   install     deploy/install.sh (binary, units, users, dirs) — starts nothing
#   configure   mirrord.yaml (shadow: true, volume UUIDs, rsyncd off),
#               import-legacy, mirrors.yaml, check-config
#   plan        mirrord migrate plan against the backed-up crontab and old DB
#   shadow      enable all mirrors in mirrors.yaml and start the agent in SHADOW
#               mode (it records decisions, executes nothing)
#   panel       nginx vhost for the panel (allow-list), start the panel, first admin
#   report      after the shadow window: shadow-report + cutover-check
#   debian-trace  give the debian mirror its own trace file
#               project/trace/<host> (as in the cron days); --host NAME
#   status      services and `mirrord ctl status`
#   all         preflight, backup, install, configure, plan, shadow (asks before each)
#
# It never touches the old system's services, its DB (read-only), cron, the
# webroot, the volumes or the instant-mirror caches, and it never turns shadow
# mode off. Phases 2-5 (going live batch by batch, public site, rsyncd,
# instant mirrors, panel host name) stay manual: follow docs/MIGRATION.md and
# use `report` / `mirrord migrate cutover-check` between steps.
#
# Run it as root from the unpacked bundle (bin/mirrord + deploy/ + docs/):
#   sudo ./deploy/setup-production.sh preflight
#   sudo ./deploy/setup-production.sh all
#   sudo ./deploy/setup-production.sh panel --domain panel.example.com --allow 10.8.0.0/24
#   sudo ./deploy/setup-production.sh report --since 7d
set -euo pipefail

PROG=${0##*/}
DEPLOY=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
BUNDLE=$(cd -- "$DEPLOY/.." && pwd)
BUNDLE_BIN=${MIRRORD_BUNDLE_BIN:-$BUNDLE/bin/mirrord}

OLD_ROOT=/opt/mirror-manager
OLD_DB=$OLD_ROOT/var/db/mirror-manager.db
WORK=/root/mirrord-cutover
CONF=/etc/mirrord
MIRRORD=/usr/local/bin/mirrord
YES=0
FORCE=0
MIRRORS_SRC=""
SINCE=7d
PANEL_DOMAIN=""
PANEL_ALLOW=""
PANEL_CERT=""
PANEL_KEY=""
PANEL_ADMIN=admin
TRACE_HOST=mirror.hostbaran.com
TRACE_MIRROR=debian

# ---------------------------------------------------------------- output
if [ -t 1 ]; then
	C_R=$'\e[31m' C_G=$'\e[32m' C_Y=$'\e[33m' C_B=$'\e[1m' C_0=$'\e[0m'
else
	C_R="" C_G="" C_Y="" C_B="" C_0=""
fi
FAILS=0
WARNS=0
step() { printf '\n%s==> %s%s\n' "$C_B" "$*" "$C_0"; }
ok()   { printf '  %sPASS%s  %s\n' "$C_G" "$C_0" "$*"; }
warn() { printf '  %sWARN%s  %s\n' "$C_Y" "$C_0" "$*"; WARNS=$((WARNS + 1)); }
fail() { printf '  %sFAIL%s  %s\n' "$C_R" "$C_0" "$*"; FAILS=$((FAILS + 1)); }
info() { printf '        %s\n' "$*"; }
die()  { printf '%s%s: %s%s\n' "$C_R" "$PROG" "$*" "$C_0" >&2; exit 1; }

confirm() { # confirm "question" -> 0 yes / 1 no
	[ "$YES" = 1 ] && return 0
	local a
	read -r -p "  $1 [y/N] " a </dev/tty || return 1
	case $a in y|Y|yes|YES) return 0 ;; *) return 1 ;; esac
}

ts() { date +%Y%m%d-%H%M%S; }

usage() {
	sed -n '2,/^set -euo/p' "$0" | sed -e '$d' -e 's/^# \{0,1\}//'
	cat <<EOF
Options:
  --yes                 do not ask (non-interactive; still stops on any FAIL)
  --force               panel: replace an existing vhost (a backup is kept)
  --old-db PATH         old DB (default $OLD_DB)
  --work DIR            backups and reports (default $WORK)
  --mirrors FILE        configure: install this mirrors.yaml instead of the import
  --since DUR           report: shadow window length (default $SINCE)
  --domain NAME         panel: host name of the panel vhost
  --allow CIDR[,CIDR]   panel: networks allowed to reach the panel (required)
  --cert FILE --key FILE  panel: TLS files (default /etc/nginx/ssl/<domain>_EC256/)
  --admin NAME          panel: first admin login (default admin)
  --host NAME           debian-trace: trace host name (default $TRACE_HOST)
  --mirror ID           debian-trace: mirror id (default $TRACE_MIRROR)
EOF
}

need_root() { [ "$(id -u)" = 0 ] || die "run as root (sudo $0 $CMD)"; }

mirrord_bin() { # the installed binary once there, else the bundle's
	if [ -x "$MIRRORD" ]; then echo "$MIRRORD"; else echo "$BUNDLE_BIN"; fi
}

cron_tz() { timedatectl show -p Timezone --value 2>/dev/null || echo UTC; }

latest_backup() { # newest backup dir or empty
	ls -1d "$WORK"/backup-* 2>/dev/null | sort | tail -n 1
}

volume_mounts() { # mount points of the volumes in mirrord.yaml (installed or example)
	local f=$CONF/mirrord.yaml
	[ -f "$f" ] || f=$DEPLOY/examples/mirrord.yaml
	awk '/^volumes:/{v=1;next} v&&/^[^ #]/{v=0} v&&$1=="mount:"{print $2}' "$f"
}

# ---------------------------------------------------------------- preflight
cmd_preflight() {
	need_root
	step "Host"
	local id="" ver=""
	if [ -r /etc/os-release ]; then
		id=$(. /etc/os-release; echo "${ID:-}")
		ver=$(. /etc/os-release; echo "${VERSION_ID:-}")
	fi
	if [ "$id" = ubuntu ] && [ "$ver" = 24.04 ]; then ok "Ubuntu $ver"
	elif [ "$id" = ubuntu ] || [ "$id" = debian ]; then warn "$id $ver (tested target is Ubuntu 24.04)"
	else fail "OS is '$id $ver', expected Ubuntu 24.04"; fi
	[ "$(uname -m)" = x86_64 ] && ok "x86_64" || fail "architecture $(uname -m): the bundle binary is linux/amd64"
	local sd; sd=$(systemctl --version 2>/dev/null | awk 'NR==1{print $2}')
	if [ -n "$sd" ] && [ "$sd" -ge 248 ] 2>/dev/null; then ok "systemd $sd"; else fail "systemd ${sd:-missing} (need >= 248)"; fi

	step "Tools"
	local t
	for t in rsync nginx findmnt mountpoint setfacl systemd-sysusers systemd-tmpfiles logrotate crontab journalctl install sha256sum; do
		if command -v "$t" >/dev/null 2>&1; then ok "$t"; else
			case $t in
				setfacl) fail "setfacl missing: apt-get install acl" ;;
				*) fail "$t missing" ;;
			esac
		fi
	done
	command -v sqlite3 >/dev/null 2>&1 && ok "sqlite3 (consistent online DB backup)" \
		|| warn "sqlite3 missing: backup copies the newest file from $OLD_ROOT/backups instead (apt-get install sqlite3 for an online copy)"
	getent group www-data >/dev/null && ok "nginx group www-data" || fail "group www-data missing (is nginx installed?)"
	if [ -x "$BUNDLE_BIN" ] && "$BUNDLE_BIN" version >/dev/null 2>&1; then
		ok "bundle binary: $("$BUNDLE_BIN" version)"
	elif [ -x "$MIRRORD" ]; then
		ok "installed binary: $("$MIRRORD" version)"
	else
		fail "no runnable mirrord binary at $BUNDLE_BIN"
	fi

	step "Old system"
	[ -d "$OLD_ROOT" ] && ok "$OLD_ROOT" || warn "$OLD_ROOT not found"
	[ -f "$OLD_DB" ] && ok "old DB $OLD_DB" || fail "old DB not found: $OLD_DB (use --old-db)"
	local u
	for u in mirrormgr-scheduler mirrormgr-worker mirrormgr-ondemand mirrormgr-web; do
		info "$u: $(systemctl is-active "$u" 2>/dev/null || true)"
	done
	local active
	active=$(crontab -l -u root 2>/dev/null | grep -v '^[[:space:]]*#' | grep -cE 'rsync|archive\.sh|releases\.sh' || true)
	if [ "$active" -gt 0 ]; then warn "$active active sync line(s) in root's crontab: cron still runs them (legacy_lock keeps mirrord apart)"
	else ok "no active sync lines in root's crontab (the old manager runs the syncs)"; fi
	if ss -ltn 2>/dev/null | grep -q '127.0.0.1:8301'; then info "old instant-mirror fetcher listens on 127.0.0.1:8301 (mirrord uses a unix socket: no clash)"; fi

	step "Volumes"
	local m uuid
	while read -r m; do
		[ -n "$m" ] || continue
		if mountpoint -q "$m"; then
			uuid=$(findmnt -no UUID "$m" 2>/dev/null || true)
			[ -n "$uuid" ] && ok "$m mounted, UUID $uuid" || warn "$m mounted but has no filesystem UUID"
			if ! findmnt -no OPTIONS "$m" | tr ',' '\n' | grep -qx nosuid; then
				warn "$m is not mounted nosuid,nodev (RUNBOOK §8)"
			fi
		else
			fail "$m is not a mountpoint"
		fi
	done < <(volume_mounts)

	step "Scripts run by mirrord directly (ubuntu, ubuntu-releases)"
	local s
	for s in /root/archive.sh /root/releases.sh; do
		if [ ! -f "$s" ]; then warn "$s not found"; continue; fi
		[ -x "$s" ] && ok "$s is executable" || fail "$s is not executable: chmod 0700 $s"
		head -c2 "$s" | grep -q '^#!' && ok "$s has a shebang" || fail "$s has no shebang: add #!/bin/sh as line 1"
	done

	step "Time"
	info "host time zone (cron): $(cron_tz)"

	printf '\n%sPreflight: %d FAIL, %d WARN%s\n' "$C_B" "$FAILS" "$WARNS" "$C_0"
	[ "$FAILS" = 0 ]
}

# ---------------------------------------------------------------- backup
cmd_backup() {
	need_root
	local B; B=$WORK/backup-$(ts)
	step "Backup to $B"
	install -d -m 0700 "$WORK" "$B"
	crontab -l -u root >"$B/crontab.root" 2>/dev/null && ok "crontab" || warn "root has no crontab"
	local s
	for s in /root/archive.sh /root/releases.sh; do
		[ -f "$s" ] && cp -a "$s" "$B/" && ok "$s"
	done
	nginx -T >"$B/nginx-T.txt" 2>&1 && ok "nginx -T" || warn "nginx -T failed (saved anyway)"
	tar -C / -czf "$B/etc-nginx.tgz" etc/nginx && ok "/etc/nginx"
	[ -f /etc/rsyncd.conf ] && cp -a /etc/rsyncd.conf "$B/" && ok "/etc/rsyncd.conf"
	[ -d "$CONF" ] && tar -C / -czf "$B/etc-mirrord.tgz" etc/mirrord && ok "/etc/mirrord (existing)"
	if [ -f "$OLD_DB" ]; then
		if command -v sqlite3 >/dev/null 2>&1; then
			sqlite3 "file:$OLD_DB?mode=ro" ".backup '$B/mirror-manager.db'" && ok "old DB (sqlite3 .backup, consistent)"
		else
			local nb; nb=$(ls -1t "$OLD_ROOT"/backups/*.db* 2>/dev/null | head -n 1 || true)
			if [ -n "$nb" ]; then cp -a "$nb" "$B/" && ok "old DB: newest backup $(basename "$nb")"
			else cp -a "$OLD_DB" "$B/mirror-manager.db" && warn "old DB copied live (may be inconsistent; install sqlite3)"; fi
		fi
	else
		warn "old DB not found: $OLD_DB"
	fi
	ls -la /mnt/mirror.hostbaran.com >"$B/webroot-listing.txt" 2>/dev/null && ok "webroot listing"
	(cd "$B" && sha256sum -- * >SHA256SUMS 2>/dev/null) || true
	chmod -R go-rwx "$B"
	ok "done: $B"
}

# ---------------------------------------------------------------- install
cmd_install() {
	need_root
	[ -x "$BUNDLE_BIN" ] || die "bundle binary missing: $BUNDLE_BIN"
	step "install.sh --dry-run"
	bash "$DEPLOY/install.sh" --binary "$BUNDLE_BIN" --dry-run
	confirm "Run install.sh for real (installs files and users, starts nothing)?" || die "aborted"
	step "install.sh"
	bash "$DEPLOY/install.sh" --binary "$BUNDLE_BIN"
	ok "installed: $("$MIRRORD" version)"
}

# ---------------------------------------------------------------- configure
yaml_set_volume_uuid() { # file mount uuid  (only fills an empty uuid of that volume)
	local f=$1 m=$2 u=$3 tmp
	tmp=$(mktemp "$f.XXXXXX")
	awk -v m="$m" -v u="$u" '
		/^volumes:/ { v = 1 }
		v && /^[^ #]/ && !/^volumes:/ { v = 0 }
		v && /^[[:space:]]*- id:/ { cur = 0 }
		v && $1 == "mount:" { cur = ($2 == m) }
		v && cur && $1 == "uuid:" && ($2 == "" || $2 == "\"\"" || $2 == "'"''"'") {
			sub(/uuid:.*/, "uuid: \"" u "\"")
		}
		{ print }' "$f" >"$tmp"
	cat "$tmp" >"$f" && rm -f "$tmp"
}

cmd_configure() {
	need_root
	[ -x "$MIRRORD" ] || die "mirrord is not installed yet: run '$PROG install' first"
	local cfg=$CONF/mirrord.yaml
	[ -f "$cfg" ] || die "$cfg missing (install.sh creates it from the example)"
	install -d -m 0700 "$WORK"
	cp -a "$cfg" "$WORK/mirrord.yaml.bak-$(ts)"

	step "mirrord.yaml"
	if grep -q '^shadow:' "$cfg"; then
		sed -i -E 's/^shadow:[[:space:]]*[a-z]+/shadow: true/' "$cfg"
	else
		printf '\nshadow: true\n' >>"$cfg"
	fi
	grep -qE '^shadow: true' "$cfg" && ok "shadow: true" || die "could not set shadow: true in $cfg"

	local tmp; tmp=$(mktemp "$cfg.XXXXXX")
	awk '/^rsyncd:/{r=1} r&&/^[^ #]/&&!/^rsyncd:/{r=0} r&&$1=="enabled:"{sub(/enabled:.*/,"enabled: false   # phase 3 (MIGRATION.md 3.3)")} {print}' "$cfg" >"$tmp"
	cat "$tmp" >"$cfg" && rm -f "$tmp"
	ok "rsyncd.enabled: false (the old rsyncd.conf stays in charge until phase 3)"

	local m uuid
	while read -r m; do
		[ -n "$m" ] || continue
		if ! mountpoint -q "$m"; then fail "$m is not mounted: uuid left empty"; continue; fi
		uuid=$(findmnt -no UUID "$m" 2>/dev/null || true)
		if [ -z "$uuid" ]; then warn "$m has no filesystem UUID"; continue; fi
		yaml_set_volume_uuid "$cfg" "$m" "$uuid"
		if awk -v m="$m" '$1=="mount:"{c=($2==m)} c&&$1=="uuid:"{print $2; exit}' "$cfg" | grep -q "$uuid"; then
			ok "$m uuid $uuid"
		else
			warn "$m: uuid already set to something else — left as is (check it!)"
		fi
	done < <(volume_mounts)
	info "check site_url, rsync_url, webroot and notify: in $cfg yourself"

	step "import-legacy (old DB read-only)"
	local imp=$WORK/import
	install -d -m 0700 "$imp"
	# Is the installed mirrors.yaml still the untouched previous import? Then a
	# rerun may replace it with the new import (a hand-edited file is kept).
	local prev_import=0
	if [ -f "$CONF/mirrors.yaml" ] && [ -f "$imp/mirrors.yaml" ] && cmp -s "$CONF/mirrors.yaml" "$imp/mirrors.yaml"; then
		prev_import=1
	fi
	if "$MIRRORD" import-legacy -db "$OLD_DB" -out "$imp" -force >"$imp/import.log" 2>&1; then
		ok "wrote $imp/mirrors.yaml and $imp/ondemand.yaml"
	else
		cat "$imp/import.log"; die "import-legacy failed"
	fi
	grep -E '^[[:space:]]*warning:' "$imp/import.log" | sed 's/^[[:space:]]*/        /' || true
	info "full output: $imp/import.log  — read every warning"
	diff -u "$DEPLOY/examples/mirrors.yaml" "$imp/mirrors.yaml" >"$imp/diff-vs-example.txt" || true
	info "difference to the curated example: $imp/diff-vs-example.txt"

	step "mirrors.yaml"
	local src=${MIRRORS_SRC:-$imp/mirrors.yaml}
	if [ -f "$CONF/mirrors.yaml" ] && [ -z "$MIRRORS_SRC" ] && [ "$prev_import" = 0 ]; then
		ok "$CONF/mirrors.yaml already exists and was edited by hand: kept (use --mirrors FILE to replace it)"
	else
		[ -f "$src" ] || die "no such file: $src"
		[ "$prev_import" = 1 ] && [ -z "$MIRRORS_SRC" ] && info "$CONF/mirrors.yaml is the unedited previous import: replacing it with the new import"
		info "installing $src"
		confirm "Install it as $CONF/mirrors.yaml?" || die "aborted (edit it, then rerun with --mirrors FILE)"
		[ -f "$CONF/mirrors.yaml" ] && cp -a "$CONF/mirrors.yaml" "$WORK/mirrors.yaml.bak-$(ts)"
		install -m 0640 -o root -g mirrord "$src" "$CONF/mirrors.yaml"
		ok "installed"
	fi
	if [ -e "$CONF/ondemand.yaml" ]; then
		warn "$CONF/ondemand.yaml exists: instant mirrors belong to phase 4 — keep it out until then"
	else
		ok "ondemand.yaml not installed (phase 4)"
	fi

	step "check-config"
	"$MIRRORD" check-config -dir "$CONF" | tee "$WORK/check-config-$(ts).txt" || die "check-config failed: fix $CONF, then rerun '$PROG configure'"
	ok "config is valid"
	[ "$FAILS" = 0 ]
}

# ---------------------------------------------------------------- plan
cmd_plan() {
	need_root
	[ -x "$MIRRORD" ] || die "mirrord is not installed"
	local B; B=$(latest_backup)
	[ -n "$B" ] && [ -f "$B/crontab.root" ] || die "no crontab backup: run '$PROG backup' first"
	local tz; tz=$(cron_tz)
	local out=$WORK/plan-$(ts).txt
	step "migrate plan (crontab $B/crontab.root, cron time zone $tz)"
	local rc=0
	"$MIRRORD" migrate plan -dir "$CONF" -old-db "$OLD_DB" -crontab "$B/crontab.root" -cron-tz "$tz" | tee "$out" || rc=$?
	# The pre-manager crontab backup is history: the old manager has changed
	# schedules and upstreams since. It only matters while root's crontab
	# still has active sync lines, so it is informational and never fails.
	local pre; pre=$(ls -1 "$OLD_ROOT"/backups/crontab.root.* 2>/dev/null | sort | tail -n 1 || true)
	if [ -n "$pre" ]; then
		local hist=$WORK/plan-pre-manager-$(ts).txt
		"$MIRRORD" migrate plan -dir "$CONF" -crontab "$pre" -cron-tz "$tz" >"$hist" 2>&1 || true
		info "for reference only: plan against the pre-manager crontab $pre -> $hist"
		info "  ($(grep -E '^[0-9]+ rows:' "$hist" | tail -n 1 || echo 'no summary')) — differences there are changes the old manager made, not mirrord"
	fi
	case $rc in
		0) ok "0 UNEXPECTED — saved to $out" ;;
		1) fail "UNEXPECTED differences (see $out). Fix mirrors.yaml or decide explicitly before phase 2." ;;
		*) fail "plan could not run (exit $rc)" ;;
	esac
	[ "$rc" = 0 ]
}

# ---------------------------------------------------------------- shadow
cmd_shadow() {
	need_root
	[ -x "$MIRRORD" ] || die "mirrord is not installed"
	grep -qE '^shadow: true' "$CONF/mirrord.yaml" || die "shadow is not true in $CONF/mirrord.yaml — refusing to start the agent"
	[ -f "$CONF/mirrors.yaml" ] || die "$CONF/mirrors.yaml missing: run '$PROG configure'"

	step "Enable every mirror for the shadow comparison"
	local list=$WORK/shadow-enabled-$(ts).txt
	cp -a "$CONF/mirrors.yaml" "$WORK/mirrors.yaml.pre-shadow-$(ts)"
	awk '/^  - id:/{id=$3} /^    enabled: false[[:space:]]*$/{print id}' "$CONF/mirrors.yaml" >"$list"
	if [ -s "$list" ]; then
		sed -i -E 's/^    enabled: false[[:space:]]*$/    enabled: true/' "$CONF/mirrors.yaml"
		ok "enabled (shadow only — nothing runs): $(tr '\n' ' ' <"$list")"
		info "list kept in $list: before phase 2 these go back to enabled: false (MIGRATION.md 2.2)"
	else
		ok "all mirrors already enabled"
	fi
	"$MIRRORD" check-config -dir "$CONF" >/dev/null || die "check-config failed"

	step "Start mirrord-agent (shadow)"
	systemctl enable --now mirrord-agent
	local i
	for i in $(seq 1 30); do
		"$MIRRORD" ctl status >/dev/null 2>&1 && break
		sleep 1
	done
	local st; st=$("$MIRRORD" ctl status 2>&1) || { echo "$st"; journalctl -u mirrord-agent -n 30 --no-pager; die "agent does not answer"; }
	if grep -q 'SHADOW' <<<"$st"; then
		ok "agent runs in SHADOW mode"
	else
		systemctl stop mirrord-agent
		echo "$st"
		die "agent is NOT in shadow mode — stopped it"
	fi
	echo "$st" | sed 's/^/        /'
	info "let it run >= 7 days, then: $PROG report --since 7d"
}

# ---------------------------------------------------------------- panel
cmd_panel() {
	need_root
	[ -x "$MIRRORD" ] || die "mirrord is not installed"
	[ -n "$PANEL_DOMAIN" ] || die "--domain is required"
	[ -n "$PANEL_ALLOW" ] || die "--allow is required (the panel must not be open to the internet)"
	case $PANEL_DOMAIN in *[!a-zA-Z0-9.-]*) die "bad --domain: $PANEL_DOMAIN" ;; esac
	local cert=${PANEL_CERT:-/etc/nginx/ssl/${PANEL_DOMAIN}_EC256/fullchain.cer}
	local key=${PANEL_KEY:-/etc/nginx/ssl/${PANEL_DOMAIN}_EC256/private.key}
	local dst=/etc/nginx/conf.d/mirrord-panel.conf
	local sample=/usr/local/share/mirrord/nginx/mirrord-panel.conf
	[ -f "$sample" ] || sample=$DEPLOY/nginx/mirrord-panel.conf

	local allow_lines="" a
	IFS=',' read -r -a nets <<<"$PANEL_ALLOW"
	for a in "${nets[@]}"; do
		a=${a// /}
		case $a in ''|*[!0-9a-fA-F.:/]*) die "bad --allow entry: '$a'" ;; esac
		allow_lines+="    allow $a;\n"
	done

	step "nginx vhost $dst"
	if [ -f "$dst" ] && [ "$FORCE" != 1 ]; then
		ok "$dst exists: kept (use --force to regenerate)"
	else
		local tmp; tmp=$(mktemp)
		awk -v dom="$PANEL_DOMAIN" -v cert="$cert" -v key="$key" -v allow="$allow_lines" '
			/server_name panel\.mirror\.example\.com;/ { sub(/panel\.mirror\.example\.com;.*/, dom ";") }
			/^[[:space:]]*ssl_certificate[[:space:]]/ { print "    ssl_certificate     " cert ";"; next }
			/^[[:space:]]*ssl_certificate_key[[:space:]]/ { print "    ssl_certificate_key " key ";"; next }
			/# allow .*PLACEHOLDER/ { if (!done) { printf "%s", allow; done = 1 }; next }
			{ print }' "$sample" >"$tmp"
		if [ ! -f "$cert" ] || [ ! -f "$key" ]; then
			# No certificate yet: install only the port-80 server (ACME + redirect),
			# so acme.sh can issue one; rerun with --force afterwards.
			awk '/^server \{/{n++} n<2{print}' "$tmp" >"$tmp.80" && mv "$tmp.80" "$tmp"
			warn "certificate $cert not found: installing the HTTP (port 80) part only"
			info "issue it:  acme.sh --issue -d $PANEL_DOMAIN -w /var/www/mirrord-acme --keylength ec-256"
			info "           acme.sh --install-cert -d $PANEL_DOMAIN --ecc --fullchain-file $cert --key-file $key --reloadcmd 'systemctl reload nginx'"
			info "then:      $PROG panel --domain $PANEL_DOMAIN --allow $PANEL_ALLOW --force"
		fi
		[ -f "$dst" ] && cp -a "$dst" "$WORK/mirrord-panel.conf.bak-$(ts)"
		install -m 0644 "$tmp" "$dst" && rm -f "$tmp"
		local nt
		if nt=$(nginx -t 2>&1); then
			systemctl reload nginx && ok "nginx -t passed, nginx reloaded"
		else
			echo "$nt" | sed 's/^/        /'
			rm -f "$dst"
			local bak; bak=$(ls -1t "$WORK"/mirrord-panel.conf.bak-* 2>/dev/null | head -n 1 || true)
			[ -n "$bak" ] && cp -a "$bak" "$dst"
			die "nginx -t failed: vhost removed/restored, nginx not reloaded"
		fi
	fi

	step "mirrord-panel"
	if ! systemctl is-active --quiet mirrord-agent; then
		die "mirrord-agent is not running: the panel reads its database. Run '$PROG shadow' first"
	fi
	systemctl enable --now mirrord-panel
	systemctl restart mirrord-panel   # a unit left failing by an older version starts fresh
	sleep 1
	systemctl is-active --quiet mirrord-panel && ok "mirrord-panel active" || { journalctl -u mirrord-panel -n 20 --no-pager; die "mirrord-panel failed"; }

	step "First admin '$PANEL_ADMIN'"
	local out
	if out=$("$MIRRORD" ctl user-add "$PANEL_ADMIN" -role admin </dev/null 2>&1); then
		echo "$out" | sed 's/^/        /'
		ok "created — note the one-time password above; TOTP enrolment at first login"
	elif grep -qiE 'exist' <<<"$out"; then
		ok "user $PANEL_ADMIN already exists"
	else
		echo "$out"; fail "user-add failed"
	fi
	info "panel: https://$PANEL_DOMAIN/  (reachable only from: $PANEL_ALLOW)"
}

# ---------------------------------------------------------------- report
cmd_report() {
	need_root
	[ -x "$MIRRORD" ] || die "mirrord is not installed"
	install -d -m 0700 "$WORK"
	local t; t=$(ts)
	local days=${SINCE%d}
	case $days in ''|*[!0-9]*) days=14 ;; esac
	local cronlog=$WORK/cron-$t.log
	journalctl -u cron --since "-$((days + 1)) days" -o short --no-pager >"$cronlog" 2>/dev/null || true
	step "migrate shadow-report (window $SINCE)"
	local rc=0
	"$MIRRORD" migrate shadow-report -dir "$CONF" -old-db "$OLD_DB" -cron-log "$cronlog" -cron-tz "$(cron_tz)" -since "$SINCE" \
		| tee "$WORK/shadow-report-$t.txt" || rc=$?
	[ "$rc" = 0 ] && ok "no MISSED/EXTRA" || fail "shadow-report found differences (exit $rc): every MISSED/EXTRA needs an explanation"
	step "migrate cutover-check"
	local rc2=0
	"$MIRRORD" migrate cutover-check -dir "$CONF" -old-db "$OLD_DB" | tee "$WORK/cutover-check-$t.txt" || rc2=$?
	[ "$rc2" = 0 ] && ok "no FAIL" || fail "cutover-check has FAIL rows (exit $rc2)"
	info "reports saved in $WORK/*-$t.txt"
	info "next: phase 2 in docs/MIGRATION.md (pilot batch raspbian, manjaro, archlinux)"
	[ "$rc" = 0 ] && [ "$rc2" = 0 ]
}

# ---------------------------------------------------------------- debian-trace
# yaml_add_trace FILE ID HOST: insert "trace:" before the "health:" key of
# mirror ID (the field order mirrors.yaml is written in). Exit 2 if the
# mirror already has a trace, 1 if it is missing, 3 if it has no health key.
yaml_add_trace() {
	local f=$1 id=$2 host=$3 tmp rc=0
	tmp=$(mktemp "$f.XXXXXX")
	awk -v id="$id" -v host="$host" '
		/^  - id: / { inblk = ($3 == id); if (inblk) found = 1 }
		inblk && /^    trace:/ { have = 1 }
		inblk && /^    health:/ && !have && !done {
			print "    trace:"
			print "      file: project/trace/" host
			print "      hostname: " host
			done = 1
		}
		{ print }
		END { if (!found) exit 1; if (have) exit 2; if (!done) exit 3 }' "$f" >"$tmp" || rc=$?
	if [ "$rc" = 0 ]; then cat "$tmp" >"$f"; fi
	rm -f "$tmp"
	return "$rc"
}

cmd_debian_trace() {
	need_root
	[ -x "$MIRRORD" ] || die "mirrord is not installed"
	local f=$CONF/mirrors.yaml
	[ -f "$f" ] || die "$f missing"
	case $TRACE_HOST in ''|*[!a-z0-9.-]*|.*|*.) die "bad --host: $TRACE_HOST" ;; esac
	step "Trace project/trace/$TRACE_HOST for mirror $TRACE_MIRROR"
	install -d -m 0700 "$WORK"
	local bak; bak=$WORK/mirrors.yaml.pre-trace-$(ts)
	cp -a "$f" "$bak"
	local rc=0
	yaml_add_trace "$f" "$TRACE_MIRROR" "$TRACE_HOST" || rc=$?
	case $rc in
		0) ok "added (backup: $bak)" ;;
		2) ok "$TRACE_MIRROR already has a trace: nothing to do"; return 0 ;;
		1) die "mirror $TRACE_MIRROR not found in $f" ;;
		*) die "mirror $TRACE_MIRROR has no health: key — add the trace by hand" ;;
	esac
	if ! "$MIRRORD" check-config -dir "$CONF" >"$WORK/check-config-trace.txt" 2>&1; then
		cp -a "$bak" "$f"
		cat "$WORK/check-config-trace.txt"
		die "check-config failed: $f restored from $bak"
	fi
	grep -A1 "^# $TRACE_MIRROR " "$WORK/check-config-trace.txt" | tail -n 1 | sed 's/^/        /'
	ok "config valid: the trace is written after each successful sync and excluded from --delete"
	if systemctl is-active --quiet mirrord-agent; then
		"$MIRRORD" ctl reload && ok "agent reloaded"
	fi
}

# ---------------------------------------------------------------- status
cmd_status() {
	local u
	for u in mirrord-agent mirrord-panel mirrord-fetcher mirrormgr-scheduler mirrormgr-worker mirrormgr-ondemand mirrormgr-web; do
		printf '  %-22s %s\n' "$u" "$(systemctl is-active "$u" 2>/dev/null || true)"
	done
	echo
	[ -x "$MIRRORD" ] && "$MIRRORD" ctl status || true
}

# ---------------------------------------------------------------- all
cmd_all() {
	need_root
	local s
	for s in preflight backup install configure plan shadow; do
		if [ "$s" != preflight ]; then
			confirm "Next step: $s. Continue?" || { echo "stopped before '$s'. Resume with: $PROG $s"; exit 0; }
		fi
		# each step in its own process, so set -e stays in force inside it
		if ! "$0" "$s" "${PASS_ARGS[@]}"; then
			echo
			die "step '$s' did not pass. Fix the FAIL lines, then rerun: $PROG $s"
		fi
	done
	cat <<EOF

${C_B}Phase 0 and 1 are done: mirrord runs in SHADOW mode beside the old system.${C_0}
Next:
  1. Panel:   $PROG panel --domain <panel host> --allow <VPN/office CIDR>
  2. Wait >= 7 days, then:  $PROG report --since 7d
  3. Phase 2+ (going live): docs/MIGRATION.md
EOF
}

# ---------------------------------------------------------------- main
# Sourced (deploy_test.go): define the functions only.
if [ "${BASH_SOURCE[0]}" != "$0" ]; then return 0; fi

CMD=${1:-help}
[ $# -gt 0 ] && shift
PASS_ARGS=("$@")
while [ $# -gt 0 ]; do
	case $1 in
		--yes|-y)   YES=1; shift ;;
		--force)    FORCE=1; shift ;;
		--old-db)   OLD_DB=${2:?}; shift 2 ;;
		--work)     WORK=${2:?}; shift 2 ;;
		--mirrors)  MIRRORS_SRC=${2:?}; shift 2 ;;
		--since)    SINCE=${2:?}; shift 2 ;;
		--domain)   PANEL_DOMAIN=${2:?}; shift 2 ;;
		--allow)    PANEL_ALLOW=${2:?}; shift 2 ;;
		--cert)     PANEL_CERT=${2:?}; shift 2 ;;
		--key)      PANEL_KEY=${2:?}; shift 2 ;;
		--admin)    PANEL_ADMIN=${2:?}; shift 2 ;;
		--host)     TRACE_HOST=${2:?}; shift 2 ;;
		--mirror)   TRACE_MIRROR=${2:?}; shift 2 ;;
		-h|--help)  CMD=help; shift ;;
		*) die "unknown option: $1 (see $PROG help)" ;;
	esac
done

case $CMD in
	preflight|backup|install|configure|plan|shadow|panel|report|status|all) "cmd_$CMD" ;;
	debian-trace) cmd_debian_trace ;;
	help|-h|--help) usage ;;
	*) usage >&2; die "unknown command: $CMD" ;;
esac
