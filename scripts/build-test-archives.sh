#!/usr/bin/env bash
set -euo pipefail

cd "$(dirname "$0")/.."
go_command="${GO:-go}"
mkdir -p bin/releases
for target in linux-amd64 linux-arm64 darwin-amd64 darwin-arm64; do
  target_os="${target%-*}"
  target_arch="${target#*-}"
  CGO_ENABLED=0 GOOS="$target_os" GOARCH="$target_arch" \
    "$go_command" build -trimpath -o "bin/$target/" ./cmd/...
  tar -czf "bin/releases/tentaicle-probe-$target.tar.gz" \
    -C "bin/$target" tentaicle tentaicle-probe tentaicle-server
done
cd bin/releases
sha256sum *.tar.gz > SHA256SUMS
