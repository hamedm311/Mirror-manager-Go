#!/usr/bin/env bash
# get.sh — download a mirrord release bundle from GitHub, verify it and run
# deploy/setup-production.sh with the given arguments (default: all).
#
#   curl -fsSL https://raw.githubusercontent.com/hamedm311/Mirror-manager-Go/main/get.sh | sudo bash -s -- all
#
# The repository is public, so no token is needed. If it is ever made
# private again, put a read-only GitHub token in GH_TOKEN (or the script asks
# for it on the terminal, input hidden); it is only sent to GitHub and never
# written to disk.
#
# Environment:
#   GH_TOKEN          GitHub token (only for a private repository)
#   MIRRORD_VERSION   release tag, e.g. v0.1.0 (default: the latest release)
#   MIRRORD_DIR       where bundles are unpacked (default /root/mirrord)
set -euo pipefail

REPO=hamedm311/Mirror-manager-Go
API=https://api.github.com/repos/$REPO
VERSION=${MIRRORD_VERSION:-latest}
DIR=${MIRRORD_DIR:-/root/mirrord}

have_tty() { { : </dev/tty; } 2>/dev/null; }
die() { printf 'get.sh: %s\n' "$*" >&2; exit 1; }
say() { printf '==> %s\n' "$*"; }

[ "$(id -u)" = 0 ] || die "run as root: curl ... | sudo bash -s -- all"
[ "$(uname -m)" = x86_64 ] || die "only linux/amd64 bundles are published"
for t in curl tar sha256sum python3; do
	command -v "$t" >/dev/null 2>&1 || die "$t is required (apt-get install $t)"
done

TOKEN=${GH_TOKEN:-${GITHUB_TOKEN:-}}
auth=()
gh_get() { # url [extra curl args...]
	local url=$1; shift
	curl -fsSL --proto '=https' --tlsv1.2 --retry 3 "${auth[@]}" -H 'X-GitHub-Api-Version: 2022-11-28' "$@" "$url"
}

if [ "$VERSION" = latest ]; then rel_url=$API/releases/latest; else rel_url=$API/releases/tags/$VERSION; fi

if [ -n "$TOKEN" ]; then auth=(-H "Authorization: Bearer $TOKEN"); fi
if ! rel=$(gh_get "$rel_url" -H 'Accept: application/vnd.github+json' 2>/dev/null); then
	if [ -z "$TOKEN" ] && have_tty; then
		read -r -s -p "GitHub token (repository is private): " TOKEN </dev/tty; echo >&2
		[ -n "$TOKEN" ] || die "no token"
		auth=(-H "Authorization: Bearer $TOKEN")
		rel=$(gh_get "$rel_url" -H 'Accept: application/vnd.github+json') || die "cannot read release '$VERSION' of $REPO (token rights?)"
	else
		die "cannot read release '$VERSION' of $REPO (private repository: set GH_TOKEN)"
	fi
fi

# tag, bundle asset id+name, checksum asset id
read -r TAG BID BNAME SID < <(python3 -c '
import json, sys
r = json.load(sys.stdin)
b = s = None
for a in r.get("assets", []):
    n = a["name"]
    if n.endswith("-linux-amd64.tar.gz"): b = a
    elif n.endswith("-linux-amd64.tar.gz.sha256"): s = a
if not b or not s:
    sys.exit("release has no linux-amd64 bundle + .sha256")
print(r["tag_name"], b["id"], b["name"], s["id"])
' <<<"$rel") || die "release $VERSION has no bundle"

case $BNAME in *[!A-Za-z0-9._-]*) die "unexpected asset name: $BNAME" ;; esac
NAME=${BNAME%.tar.gz}
say "release $TAG: $BNAME"

install -d -m 0700 "$DIR"
tmp=$(mktemp -d "$DIR/.get.XXXXXX")
trap 'rm -rf -- "$tmp"' EXIT
gh_get "$API/releases/assets/$BID" -H 'Accept: application/octet-stream' -o "$tmp/$BNAME"
gh_get "$API/releases/assets/$SID" -H 'Accept: application/octet-stream' -o "$tmp/$BNAME.sha256"
(cd "$tmp" && sha256sum -c "$BNAME.sha256") || die "checksum mismatch for $BNAME"

say "unpacking into $DIR/$NAME"
rm -rf -- "${DIR:?}/$NAME"
tar -C "$tmp" -xzf "$tmp/$BNAME" --no-same-owner
[ -d "$tmp/$NAME" ] || die "bundle does not contain $NAME/"
(cd "$tmp/$NAME" && sha256sum -c --quiet SHA256SUMS) || die "bundle contents do not match SHA256SUMS"
mv "$tmp/$NAME" "$DIR/$NAME"
ln -sfn "$NAME" "$DIR/current"
rm -rf -- "$tmp"; trap - EXIT   # exec below would skip the EXIT trap
say "bundle ready: $DIR/current -> $NAME ($("$DIR/$NAME/bin/mirrord" version))"

[ $# -gt 0 ] || set -- all
say "deploy/setup-production.sh $*"
cd "$DIR/$NAME"
# stdin is this script when piped from curl: give the setup its terminal back
if have_tty; then
	exec bash deploy/setup-production.sh "$@" </dev/tty
fi
exec bash deploy/setup-production.sh "$@"
