#!/usr/bin/env bash
# make-bundle.sh — build the linux/amd64 binary and pack the install bundle:
#   dist/mirrord-<version>-linux-amd64.tar.gz
#     bin/mirrord  deploy/  docs/  README.md  SHA256SUMS
# Copy it to the mirror host, unpack, run deploy/setup-production.sh.
set -euo pipefail
cd -- "$(dirname -- "${BASH_SOURCE[0]}")/.."
VERSION=${VERSION:-$(git describe --always --dirty 2>/dev/null || echo dev)}
NAME=mirrord-$VERSION-linux-amd64
OUT=dist/$NAME
rm -rf "$OUT" && mkdir -p "$OUT/bin"
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X main.version=$VERSION" -o "$OUT/bin/mirrord" ./cmd/mirrord
cp -a deploy docs README.md "$OUT/"
find "$OUT/deploy" -name '*_test.go' -delete -o -name '*.go' -delete
(cd "$OUT" && find . -type f ! -name SHA256SUMS -print0 | sort -z | xargs -0 sha256sum >SHA256SUMS)
tar -C dist -czf "dist/$NAME.tar.gz" --owner=0 --group=0 "$NAME"
(cd dist && sha256sum "$NAME.tar.gz" >"$NAME.tar.gz.sha256")
echo "dist/$NAME.tar.gz"
