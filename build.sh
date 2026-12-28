#!/bin/sh
# Builds all four programs into dist/. Needs only Go 1.24 or newer.
set -e
cd "$(dirname "$0")"
v=${1:-0.7.0}
for t in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64; do
  CGO_ENABLED=0 GOOS=${t%/*} GOARCH=${t#*/} go build -trimpath -ldflags "-s -w -X jam/internal/app.Version=$v" -o "dist/bin/jam-${t%/*}-${t#*/}" ./cmd/jam
done
(cd dist/bin && if command -v sha256sum >/dev/null 2>&1; then sha256sum jam-*; else shasum -a 256 jam-*; fi > SHA256SUMS)
