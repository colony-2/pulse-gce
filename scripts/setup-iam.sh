#!/usr/bin/env bash
set -euo pipefail

usage() {
  cat <<'EOF'
Usage: bash scripts/setup-iam.sh --project PROJECT_ID --region REGION --subnet SUBNET
                                [--prefix pulse-gce] [--apply]

Print the IAM plan for an existing subnet in the same project. No gcloud calls
are made unless --apply is passed. Apply creates new identities and custom
roles; it does not adopt existing ones, grant human access, or issue keys.
Choose an unused prefix of 5 to 20 characters: lowercase letters, digits,
or hyphens; start with a letter and end with a letter or digit.
See docs/operator-setup.md.
EOF
}

fail() { printf 'setup-iam: %s\n' "$1" >&2; exit 1; }

project='' region='' subnet='' prefix='pulse-gce' apply=false
while (( $# )); do
  case "$1" in
    --project|--region|--subnet|--prefix)
      [[ $# -ge 2 && $2 != -* && -n $2 ]] || fail "missing value for $1"
      case "$1" in
        --project) project=$2 ;;
        --region) region=$2 ;;
        --subnet) subnet=$2 ;;
        --prefix) prefix=$2 ;;
      esac
      shift 2 ;;
    --apply) apply=true; shift ;;
    --help|-h) usage; exit 0 ;;
    *) fail 'unknown argument (see --help)' ;;
  esac
done

[[ $project =~ ^[a-z][a-z0-9-]{4,28}[a-z0-9]$ ]] || fail 'supply a project ID with --project'
[[ $region =~ ^[a-z]+(-[a-z]+)+[0-9]+$ ]] || fail 'supply a region with --region'
[[ $subnet =~ ^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$ ]] || fail 'supply a subnet name with --subnet'
[[ $prefix =~ ^[a-z][a-z0-9-]{3,18}[a-z0-9]$ ]] || fail 'prefix must be 5 to 20 characters: lowercase letters, digits, or hyphens; start with a letter and end with a letter or digit'

runtime_id="$prefix-runtime"
prepare_id="$prefix-prepare"
worker_id="$prefix-worker-vm"
build_id="$prefix-build-vm"
account_ids=("$runtime_id" "$prepare_id" "$worker_id" "$build_id")
for account_id in "${account_ids[@]}"; do
  [[ $account_id =~ ^[a-z][a-z0-9-]{4,28}[a-z0-9]$ ]] || fail "generated service account ID is invalid: $account_id"
done
runtime_adc="$runtime_id@$project.iam.gserviceaccount.com"
prepare_adc="$prepare_id@$project.iam.gserviceaccount.com"
worker_account="$worker_id@$project.iam.gserviceaccount.com"
build_account="$build_id@$project.iam.gserviceaccount.com"
role_prefix=${prefix//-/_}
runtime_role="${role_prefix}_runtime"
prepare_role="${role_prefix}_prepare"
subnet_role="${role_prefix}_subnet"

instance_permissions=(
  compute.instances.create compute.instances.get compute.instances.delete
  compute.instances.setLabels compute.instances.setMetadata compute.instances.setServiceAccount
  compute.disks.create compute.disks.setLabels compute.disks.get compute.disks.delete
  compute.images.useReadOnly compute.zoneOperations.get
)
prepare_permissions=(
  "${instance_permissions[@]}" compute.instances.stop compute.instances.getSerialPortOutput
  compute.disks.useReadOnly compute.images.create compute.images.setLabels
  compute.images.get compute.images.delete compute.globalOperations.get
)
runtime_permissions=("${instance_permissions[@]}" logging.logEntries.list)

if $apply; then
  command -v gcloud >/dev/null || fail 'gcloud is required for --apply'
  export CLOUDSDK_CORE_LOG_HTTP=false
  printf 'Applying new IAM resources in %s. A failed apply may leave partial changes.\n' "$project"
else
  printf 'Preview only (no gcloud calls). Re-run with --apply after review.\n'
fi

run() {
  local command=(gcloud "$@" "--project=$project" --quiet)
  printf '%q ' "${command[@]}"; printf '\n'
  if $apply; then
    "${command[@]}" >/dev/null || fail 'gcloud failed; stopped. Inspect the last command and any partial changes before proceeding.'
  fi
}

create_role() {
  local role=$1 permissions
  shift
  local IFS=,
  permissions="$*"
  run iam roles create "$role" "--title=$role" --stage=GA "--permissions=$permissions"
}

bind_project() {
  run projects add-iam-policy-binding "$project" "--member=serviceAccount:$1" "--role=projects/$project/roles/$2" --condition=None
}

bind_subnet() {
  run compute networks subnets add-iam-policy-binding "$subnet" "--region=$region" \
    "--member=serviceAccount:$1" "--role=projects/$project/roles/$subnet_role"
}

allow_attach() {
  run iam service-accounts add-iam-policy-binding "$1" "--member=serviceAccount:$2" \
    --role=roles/iam.serviceAccountUser --condition=None
}

for account_id in "${account_ids[@]}"; do
  run iam service-accounts create "$account_id" "--display-name=$account_id"
done
create_role "$runtime_role" "${runtime_permissions[@]}"
create_role "$prepare_role" "${prepare_permissions[@]}"
create_role "$subnet_role" compute.subnetworks.use
bind_project "$runtime_adc" "$runtime_role"
bind_project "$prepare_adc" "$prepare_role"
bind_subnet "$runtime_adc"
bind_subnet "$prepare_adc"
allow_attach "$worker_account" "$runtime_adc"
allow_attach "$worker_account" "$prepare_adc"
allow_attach "$build_account" "$prepare_adc"

printf '\nserver ADC: %s\nsetup/upgrade ADC: %s\n--guest-account: %s\n--build-account: %s\n--subnet: projects/%s/regions/%s/subnetworks/%s\n' \
  "$runtime_adc" "$prepare_adc" "$worker_account" "$build_account" "$project" "$region" "$subnet"
