#!/usr/bin/env bash
set -euo pipefail

[[ $# == 3 && $1 =~ ^[0-9]+\.[0-9]+\.[0-9]+([-+][A-Za-z0-9.-]+)?$ && $2 =~ ^(arm64|amd64)$ ]] || {
  printf 'Usage: bash scripts/package-linux.sh VERSION amd64|arm64 OUTPUT_DIRECTORY\n' >&2
  exit 2
}
version=$1 arch=$2
mkdir -p -- "$3"
out=$(cd "$3" && pwd)
cd "$(dirname "$0")/.."
export CGO_ENABLED=0 GOOS=linux GOWORK=off GOTOOLCHAIN=local GOFLAGS=''
name="pulse-gce-$version-linux-$arch"
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
install -d "$work/$name/bin" "$work/$name/libexec/pulse-gce"
GOARCH=$arch go build -mod=readonly -trimpath -buildvcs=false -ldflags "-X github.com/colony-2/pulse-gce/cli.Version=$version" -o "$work/$name/bin/pulse-gce" ./cmd/pulse-gce
for guest in arm64 amd64; do
  GOARCH=$guest go build -mod=readonly -trimpath -buildvcs=false -o "$work/$name/libexec/pulse-gce/pulse-gce-guest-$guest" ./cmd/pulse-gce-guest
done
install -m 0644 docs/operator-setup.md "$work/$name/INSTALL.md"
tar -C "$work" -czf "$out/$name.tar.gz" "$name"
(cd "$out"; sha256sum "$name.tar.gz" > "$name.tar.gz.sha256")
printf '%s\n' "$out/$name.tar.gz"
