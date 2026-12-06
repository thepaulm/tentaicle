#!/usr/bin/env bash
set -euo pipefail

if [[ $# -ne 1 || -z "$1" ]]; then
  printf 'Usage: %s OUTPUT_DIRECTORY\n' "$0" >&2
  exit 2
fi

mkdir -p -- "$1"
output_dir="$(cd -- "$1" && pwd -P)"
deploy_dir="$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd -P)"
package_dir="$(mktemp -d -- "$output_dir/.package.XXXXXXXX")"
trap 'rm -rf -- "$package_dir"' EXIT

cd -- "$deploy_dir/.."
CGO_ENABLED=0 GOOS=linux GOARCH="${GOARCH:-amd64}" \
  "${GO:-go}" build -mod=readonly -trimpath -o "$package_dir/tentaicle-server" ./cmd/tentaicle-server
install -m 0644 -- "$deploy_dir/systemd/tentaicle.service" \
  "$deploy_dir/systemd/tentaicle-probe.service" "$package_dir/"

mv -fT -- "$package_dir/tentaicle-server" "$output_dir/tentaicle-server"
mv -fT -- "$package_dir/tentaicle.service" "$output_dir/tentaicle.service"
mv -fT -- "$package_dir/tentaicle-probe.service" "$output_dir/tentaicle-probe.service"
