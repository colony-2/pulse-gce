#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."

work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
export MOCK_GCLOUD_LOG="$work/gcloud.log"
unset MOCK_GCLOUD_FAIL
cat > "$work/gcloud" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$MOCK_GCLOUD_LOG"
[[ ${CLOUDSDK_CORE_LOG_HTTP:-} == false ]]
if [[ "$1 $2 $3" == 'iam service-accounts create' ]]; then
  [[ $4 =~ ^[a-z][a-z0-9-]{4,28}[a-z0-9]$ ]] || { printf 'mock gcloud: invalid account ID: %s\n' "$4" >&2; exit 1; }
fi
[[ -z ${MOCK_GCLOUD_FAIL:-} || $* != "$MOCK_GCLOUD_FAIL"* ]]
printf 'MOCK_STDOUT_MUST_NOT_BE_PRINTED\n'
EOF
chmod 0700 "$work/gcloud"
export PATH="$work:$PATH"

check() { if ! "$@"; then printf 'IAM check failed: %s\n' "$*" >&2; exit 1; fi; }
setup=(bash scripts/setup-iam.sh)
scope=(--project example-pulse --region us-central1 --subnet worker-subnet)
args=("${scope[@]}" --prefix test-pulse)

"${setup[@]}" "${args[@]}" > "$work/preview"
check test ! -e "$MOCK_GCLOUD_LOG"
check grep -q '^Preview only' "$work/preview"
check grep -q '^server ADC: test-pulse-runtime@example-pulse.iam.gserviceaccount.com$' "$work/preview"
check grep -q '^setup/upgrade ADC: test-pulse-prepare@example-pulse.iam.gserviceaccount.com$' "$work/preview"
check grep -q '^--guest-account: test-pulse-worker-vm@example-pulse.iam.gserviceaccount.com$' "$work/preview"
check grep -q '^--build-account: test-pulse-build-vm@example-pulse.iam.gserviceaccount.com$' "$work/preview"
check grep -q '^--subnet: projects/example-pulse/regions/us-central1/subnetworks/worker-subnet$' "$work/preview"
printf 'PASS: IAM preview prints settings and never calls gcloud.\n'

if "${setup[@]}" "${args[@]}" --prefix '--injected' --apply > "$work/invalid" 2>&1; then
  printf 'Invalid invocation unexpectedly succeeded\n' >&2; exit 1
fi
check test ! -e "$MOCK_GCLOUD_LOG"
check grep -q 'missing value for --prefix' "$work/invalid"
printf 'PASS: invalid invocation fails before gcloud.\n'

"${setup[@]}" "${args[@]}" --apply > "$work/apply"
check test "$(wc -l < "$MOCK_GCLOUD_LOG")" -eq 14
check test "$(grep -c -- ' --project=example-pulse --quiet$' "$MOCK_GCLOUD_LOG")" -eq 14
sed -n '/^gcloud /s/\\,/,/g; /^gcloud /s/^gcloud \(.*\) $/\1/p' "$work/preview" > "$work/preview-calls"
check diff -u "$work/preview-calls" "$MOCK_GCLOUD_LOG"
if grep -q -E 'MOCK_STDOUT|keys create|roles/(owner|editor|iam\.serviceAccountTokenCreator)|useExternalIp' "$work/apply"; then
  printf 'Apply exposed mocked command output or requested unexpected access\n' >&2; exit 1
fi

role_permissions() {
  sed -n "s/^iam roles create $1 .* --permissions=\([^ ]*\) .*/\1/p" "$MOCK_GCLOUD_LOG" | tr ',' '\n' | sort
}
cat > "$work/runtime" <<'EOF'
compute.disks.create
compute.disks.delete
compute.disks.get
compute.disks.setLabels
compute.images.useReadOnly
compute.instances.create
compute.instances.delete
compute.instances.get
compute.instances.setLabels
compute.instances.setMetadata
compute.instances.setServiceAccount
compute.zoneOperations.get
logging.logEntries.list
EOF
cat > "$work/prepare-only" <<'EOF'
compute.disks.useReadOnly
compute.globalOperations.get
compute.images.create
compute.images.delete
compute.images.get
compute.images.setLabels
compute.instances.getSerialPortOutput
compute.instances.stop
EOF
role_permissions test_pulse_runtime > "$work/actual-runtime"
check diff -u "$work/runtime" "$work/actual-runtime"
{ sed '/^logging\./d' "$work/runtime"; cat "$work/prepare-only"; } | sort > "$work/prepare"
role_permissions test_pulse_prepare > "$work/actual-prepare"
check diff -u "$work/prepare" "$work/actual-prepare"
check test "$(role_permissions test_pulse_subnet)" = compute.subnetworks.use

suffix=@example-pulse.iam.gserviceaccount.com
role=projects/example-pulse/roles/test_pulse
for kind in runtime prepare; do
  caller="test-pulse-$kind$suffix"
  check grep -Fqx "iam service-accounts create test-pulse-$kind --display-name=test-pulse-$kind --project=example-pulse --quiet" "$MOCK_GCLOUD_LOG"
  check grep -Fqx "projects add-iam-policy-binding example-pulse --member=serviceAccount:$caller --role=${role}_$kind --condition=None --project=example-pulse --quiet" "$MOCK_GCLOUD_LOG"
  check grep -Fqx "compute networks subnets add-iam-policy-binding worker-subnet --region=us-central1 --member=serviceAccount:$caller --role=${role}_subnet --project=example-pulse --quiet" "$MOCK_GCLOUD_LOG"
  check grep -Fqx "iam service-accounts add-iam-policy-binding test-pulse-worker-vm$suffix --member=serviceAccount:$caller --role=roles/iam.serviceAccountUser --condition=None --project=example-pulse --quiet" "$MOCK_GCLOUD_LOG"
done
for kind in worker build; do
  check grep -Fqx "iam service-accounts create test-pulse-$kind-vm --display-name=test-pulse-$kind-vm --project=example-pulse --quiet" "$MOCK_GCLOUD_LOG"
done
check grep -Fqx "iam service-accounts add-iam-policy-binding test-pulse-build-vm$suffix --member=serviceAccount:test-pulse-prepare$suffix --role=roles/iam.serviceAccountUser --condition=None --project=example-pulse --quiet" "$MOCK_GCLOUD_LOG"
printf 'PASS: mock apply matches the preview, exact role permissions, subnet scope, and account-level attachment bindings.\n'

: > "$MOCK_GCLOUD_LOG"
export MOCK_GCLOUD_FAIL='iam roles create test_pulse_prepare '
if "${setup[@]}" "${args[@]}" --apply > "$work/failure" 2>&1; then
  printf 'Apply ignored mocked failure\n' >&2; exit 1
fi
check test "$(wc -l < "$MOCK_GCLOUD_LOG")" -eq 6
check grep -q 'gcloud failed; stopped' "$work/failure"
printf 'PASS: mock apply stops on the first failing command.\n'

unset MOCK_GCLOUD_FAIL
export MOCK_GCLOUD_LOG="$work/prefix-boundary-command.log"
max_prefix=abcdefghijklmnopqrst
check test "${#max_prefix}" -eq 20
"${setup[@]}" "${scope[@]}" --prefix "$max_prefix" > "$work/max-preview"
check test ! -e "$MOCK_GCLOUD_LOG"
check grep -Fq "gcloud iam service-accounts create $max_prefix-worker-vm " "$work/max-preview"
"${setup[@]}" "${scope[@]}" --prefix "$max_prefix" --apply > "$work/max-apply"
check test "$(wc -l < "$MOCK_GCLOUD_LOG")" -eq 14
check grep -Fq "iam service-accounts create $max_prefix-worker-vm " "$MOCK_GCLOUD_LOG"
printf 'PASS: 20-character prefix succeeds in preview and mock apply.\n'

too_long=${max_prefix}u
check test "${#too_long}" -eq 21
export MOCK_GCLOUD_LOG="$work/invalid-prefix-command.log"
for mode in apply preview; do
  extra=()
  if [[ $mode == apply ]]; then extra=(--apply); fi
  if "${setup[@]}" "${scope[@]}" --prefix "$too_long" "${extra[@]}" > "$work/long-output" 2> "$work/long-error"; then
    printf '21-character prefix unexpectedly succeeded in %s\n' "$mode" >&2; exit 1
  fi
  if [[ -e $MOCK_GCLOUD_LOG ]]; then
    printf '21-character prefix reached gcloud in %s:\n' "$mode" >&2
    cat "$MOCK_GCLOUD_LOG" >&2
    exit 1
  fi
  check test ! -s "$work/long-output"
  check grep -Fq 'prefix must be 5 to 20 characters' "$work/long-error"
done
printf 'PASS: 21-character prefix is rejected in preview and apply before any gcloud call.\n'
