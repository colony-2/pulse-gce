#!/usr/bin/env bash
set -euo pipefail
umask 077
cd "$(dirname "$0")/.."
for tool in go git curl jq rg sha256sum tar flock; do
  command -v "$tool" >/dev/null || { printf 'missing required verification tool: %s\n' "$tool" >&2; exit 1; }
done
unset GOOGLE_APPLICATION_CREDENTIALS CLOUDSDK_CONFIG GOOGLE_CLOUD_PROJECT GCLOUD_PROJECT
export GOTOOLCHAIN=local GOWORK=off
bash scripts/bootstrap-cloud-test.sh
work=$(mktemp -d)
emulator_pid=''
cleanup() {
  if [[ -n "$emulator_pid" ]]; then kill "$emulator_pid" 2>/dev/null || true; wait "$emulator_pid" 2>/dev/null || true; fi
  if [[ -z ${passed:-} && -f "$work/floci.log" ]]; then tail -n 80 "$work/floci.log" >&2; fi
  rm -r -- "$work"
}
trap cleanup EXIT
image=sha256:3eb274313021731ec5d1f2ef5b767598f674ce94747bb177546679f1e06fdca9
revision=edd429647172c3f14c19727cc078dbf97e9e1683
case $(uname -m) in
  x86_64) arch=amd64 ;;
  aarch64) arch=arm64 ;;
  *) printf 'Floci verification needs Linux AMD64 or ARM64\n' >&2; exit 1 ;;
esac
printf 'Floci pinned revision %s, image %s (%s)\n' "$revision" "$image" "$arch"
checksum() { printf '%s  %s\n' "${1#sha256:}" "$2" | sha256sum --status --check; }
if [[ -n ${PULSE_GCE_FLOCI_NATIVE:-} ]]; then
  [[ "$arch" == amd64 ]] && checksum 6a6a8d3d32221a3b76dacc0d51d790d907590ca2d428c36194caa028cb6e5610 "$PULSE_GCE_FLOCI_NATIVE"
  install -m 0700 "$PULSE_GCE_FLOCI_NATIVE" "$work/floci"
else
  registry=https://registry-1.docker.io/v2/floci/floci-gcp
  token=$(curl -fsS --retry 2 --max-time 30 'https://auth.docker.io/token?service=registry.docker.io&scope=repository:floci/floci-gcp:pull' | jq -er .token)
  fetch() { curl -fsSL --retry 2 --max-time 120 -H "Authorization: Bearer $token" "$@"; }
  fetch -H 'Accept: application/vnd.oci.image.index.v1+json' "$registry/manifests/$image" -o "$work/index"
  checksum "$image" "$work/index"
  manifest=$(jq -er --arg arch "$arch" '.manifests[] | select(.platform.os == "linux" and .platform.architecture == $arch) | .digest' "$work/index")
  fetch -H 'Accept: application/vnd.oci.image.manifest.v1+json' "$registry/manifests/$manifest" -o "$work/manifest"
  checksum "$manifest" "$work/manifest"
  config=$(jq -er '.config.digest' "$work/manifest")
  fetch "$registry/blobs/$config" -o "$work/config"
  checksum "$config" "$work/config"
  jq -e --arg revision "$revision" '.config.Labels["org.opencontainers.image.revision"] == $revision' "$work/config" >/dev/null
  layer=$(jq -er '.layers[-1].digest' "$work/manifest")
  fetch "$registry/blobs/$layer" -o "$work/layer"
  checksum "$layer" "$work/layer"
  tar -xOf "$work/layer" app/application > "$work/floci"
  chmod 0700 "$work/floci"
  unset token
fi
port=$((40000 + RANDOM % 20000))
(
  cd "$work"
  exec env -i PATH="$PATH" HOME="$work" TMPDIR="$work" \
    FLOCI_GCP_DEFAULT_PROJECT_ID=pulse-test \
    FLOCI_GCP_PORT="$port" FLOCI_GCP_BASE_URL="http://127.0.0.1:$port" \
    FLOCI_GCP_STORAGE_MODE=memory FLOCI_GCP_STORAGE_PERSISTENT_PATH="$work" \
    FLOCI_GCP_SERVICES_COMPUTE_MOCK=true FLOCI_GCP_DNS_CONTAINER_FALLBACK_ENABLED=false \
    FLOCI_GCP_SERVICES_CLOUDRUN_ENABLED=false FLOCI_GCP_SERVICES_GKE_ENABLED=false \
    FLOCI_GCP_SERVICES_CLOUDSQL_ENABLED=false FLOCI_GCP_SERVICES_KAFKA_ENABLED=false \
    "$work/floci" -Dquarkus.http.host=127.0.0.1
) > "$work/floci.log" 2>&1 &
emulator_pid=$!
endpoint="http://127.0.0.1:$port"
for attempt in {1..50}; do
  kill -0 "$emulator_pid"
  if curl --noproxy '*' -fsS --max-time 1 "$endpoint/health" > "$work/health" 2>/dev/null && jq -e '.cloud == "gcp" and .status == "UP"' "$work/health" >/dev/null; then break; fi
  sleep .1
done
jq -e '.cloud == "gcp" and .status == "UP"' "$work/health" >/dev/null
PULSE_GCE_FLOCI_ENDPOINT="$endpoint/compute/v1" go test -count=1 -v ./...
go vet ./...
for package_arch in arm64 amd64; do
  bundle=$(bash scripts/package-linux.sh 0.1.0 "$package_arch" "$work")
  (cd "$work"; sha256sum --check "${bundle##*/}.sha256")
  entries=$(tar -tzf "$bundle")
  for path in bin/pulse-gce libexec/pulse-gce/pulse-gce-guest-arm64 libexec/pulse-gce/pulse-gce-guest-amd64; do
    rg -Fqx "pulse-gce-0.1.0-linux-$package_arch/$path" <<<"$entries"
  done
done
tar -xzf "$work/pulse-gce-0.1.0-linux-$arch.tar.gz" -C "$work"
cli="$work/pulse-gce-0.1.0-linux-$arch/bin/pulse-gce"
HOME="$work" "$cli" --version
if HOME="$work" "$cli" images --json > "$work/missing-image-project" 2>&1; then exit 1; fi
rg -q 'dedicated --image-project' "$work/missing-image-project"
printf 'Built and verified both Linux bundles and the cloud-only command contract.\n'
passed=yes
