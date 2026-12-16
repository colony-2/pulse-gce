#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
export MOCK_DIR=$work
export PATH="$work:$PATH"
cat > "$work/plan.json" <<'EOF'
{
  "image_project":"image-test", "image_project_number":"2002", "image_parent":"folder/123", "image_billing":"AAAAAA-BBBBBB-CCCCCC",
  "worker_project":"worker-test", "worker_project_number":"1001", "zone":"us-central1-a", "subnet":"pulse-subnet",
  "runtime_adc":"runtime@worker-test.iam.gserviceaccount.com", "preparation_adc":"prepare@worker-test.iam.gserviceaccount.com",
  "cleanup_adc":"cleaner@worker-test.iam.gserviceaccount.com", "worker_account":"worker-vm@worker-test.iam.gserviceaccount.com",
  "build_account":"builder@worker-test.iam.gserviceaccount.com",
  "serial_view":"projects/log-test/locations/global/buckets/workers/views/pulse-serial",
  "preemption_view":"projects/log-test/locations/global/buckets/workers/views/pulse-preemption",
  "serial_source_review":"serial-review-fixture",
  "account_ids": {
    "runtime@worker-test.iam.gserviceaccount.com":"501", "prepare@worker-test.iam.gserviceaccount.com":"501",
    "cleaner@worker-test.iam.gserviceaccount.com":"501", "worker-vm@worker-test.iam.gserviceaccount.com":"501", "builder@worker-test.iam.gserviceaccount.com":"501"
  }
}
EOF
cat > "$work/gcloud" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
cd "$MOCK_DIR"
printf '%s\n' "$*" >> calls
value() { local arg; for arg in "$@"; do if [[ $arg == "--$option="* ]]; then printf '%s' "${arg#*=}"; return; fi; done; }
option=project project=$(value "$@")
option=permissions permissions=$(value "$@")
option=role role=$(value "$@")
option=member member=$(value "$@")
option=condition condition=$(value "$@")
expression=''
if [[ $condition == *'|expression='* ]]; then expression=${condition#*|expression=}; fi
read_command=true
if [[ " $* " != *' --format=json '* ]]; then read_command=false; fi
case "$1 $2 $3" in
  'projects describe worker-test') printf '{"projectId":"worker-test","projectNumber":"1001","lifecycleState":"ACTIVE"}\n' ;;
  'projects describe image-test')
    if [[ ! -f image-created ]]; then echo 'NOT_FOUND: image project' >&2; exit 1; fi
    printf '{"projectId":"image-test","projectNumber":"%s","lifecycleState":"ACTIVE","parent":{"type":"folder","id":"%s"}}\n' "${MOCK_PROJECT_NUMBER:-2002}" "${MOCK_PARENT:-123}" ;;
  'projects create image-test') touch image-created ;;
  'iam service-accounts describe')
    jq -n --arg email "$4" --arg uniqueId "${MOCK_ACCOUNT_ID:-501}" '{email:$email,uniqueId:$uniqueId,projectId:"worker-test",disabled:false}' ;;
  'compute networks subnets')
    if [[ $4 == describe ]]; then printf '{"selfLink":"https://www.googleapis.com/compute/v1/projects/worker-test/regions/us-central1/subnetworks/pulse-subnet"}\n'; else :; fi ;;
  'billing projects describe')
    if [[ -f billing-linked ]]; then printf '{"billingEnabled":true,"billingAccountName":"billingAccounts/%s"}\n' "${MOCK_BILLING:-AAAAAA-BBBBBB-CCCCCC}"; else printf '{"billingEnabled":false}\n'; fi ;;
  'billing projects link') touch billing-linked ;;
  'services list --enabled')
    if [[ $project == worker-test ]]; then printf '[{"config":{"name":"compute.googleapis.com"}},{"config":{"name":"logging.googleapis.com"}}]\n';
    elif [[ -f compute-enabled ]]; then printf '[{"config":{"name":"compute.googleapis.com"}}]\n'; else printf '[]\n'; fi ;;
  'services enable compute.googleapis.com') [[ $project == image-test ]]; touch compute-enabled ;;
  'iam roles describe') if [[ ! -f "$project.$4.role" ]]; then echo 'NOT_FOUND: role' >&2; exit 1; fi; cat "$project.$4.role" ;;
  'iam roles create') jq -n --arg permissions "$permissions" '{includedPermissions:($permissions|split(",")),stage:"GA"}' > "$project.$4.role" ;;
  'logging views describe')
    log_id=serialconsole.googleapis.com/serial_port_1_output
    if [[ $4 == pulse-preemption ]]; then log_id=cloudaudit.googleapis.com/system_event; fi
    filter="source(\"projects/worker-test\") AND resource.type = \"gce_instance\" AND log_id(\"$log_id\")"
    jq -n --arg name "projects/log-test/locations/global/buckets/workers/views/$4" --arg filter "${MOCK_FILTER:-$filter}" '{name:$name,filter:$filter}' ;;
  *)
    [[ " $* " == *' get-iam-policy '* || " $* " == *' add-iam-policy-binding '* ]] || { echo "unexpected gcloud call: $*" >&2; exit 94; } ;;
esac
if [[ " $* " == *' add-iam-policy-binding '* || " $* " == *' get-iam-policy '* ]]; then
  resource=''; key=''
  for arg; do
    if [[ $resource == yes ]]; then key=$arg; break; fi
    if [[ $arg == get-iam-policy || $arg == add-iam-policy-binding ]]; then resource=yes; fi
  done
  file="$project.$key.bindings"
  if $read_command; then
    if [[ -f $file ]]; then jq -s '{bindings:.}' "$file"; else printf '{"bindings":[]}\n'; fi
  else
    jq -n --arg role "$role" --arg member "$member" --arg expression "$expression" '{role:$role,members:[$member],condition:{expression:$expression}}' >> "$file"
  fi
fi
if ! $read_command; then
  printf '%s\n' "$*" >> mutations
  if [[ -n ${MOCK_LOSE:-} && $* == "$MOCK_LOSE"* ]]; then exit 1; fi
fi
EOF
chmod 0700 "$work/gcloud"
bootstrap=(bash scripts/bootstrap-cloud.sh)
plan="$work/plan.json"
"${bootstrap[@]}" "$plan" > "$work/preview"
[[ ! -e $work/calls ]]
rg -q 'Withheld target delete binding' "$work/preview"
rg -q 'compute.instances.list' "$work/preview"
if rg -q 'compute\.(disks|zoneOperations)\.list|logging\.logEntries\.list|roles/(editor|owner)|service-accounts create' "$work/preview"; then exit 1; fi

jq '.image_project_number=""' "$plan" > "$work/create.json"
if MOCK_LOSE='projects create' "${bootstrap[@]}" "$work/create.json" --apply > "$work/run" 2>&1; then exit 1; fi
[[ -f $work/image-created ]]
if "${bootstrap[@]}" "$work/create.json" --apply > "$work/run" 2>&1; then exit 1; fi
rg -q 'confirm the assigned image project number' "$work/run"
for invalid in MOCK_PROJECT_NUMBER=9009 MOCK_PARENT=9009 MOCK_ACCOUNT_ID=9009; do
  : > "$work/mutations"
  if env "$invalid" "${bootstrap[@]}" "$plan" --apply > "$work/run" 2>&1; then exit 1; fi
  [[ ! -s $work/mutations ]]
done
for loss in 'billing projects link' 'services enable' 'projects add-iam-policy-binding'; do
  if MOCK_LOSE="$loss" "${bootstrap[@]}" "$plan" --apply > "$work/run" 2>&1; then exit 1; fi
  rg -q 'mutation not confirmed' "$work/run"
done
"${bootstrap[@]}" "$plan" --apply > "$work/run"
rg -q 'Withheld target delete binding' "$work/run"
[[ $(rg -c '^billing projects link' "$work/mutations") == 1 ]]
[[ $(rg -c '^services enable' "$work/mutations") == 1 ]]
[[ $(rg -c 'pulse_cloud_runtime_list --condition=None' "$work/mutations") == 1 ]]
if rg -q 'add-iam-policy-binding.*pulse_cloud_image_delete' "$work/mutations"; then exit 1; fi
cp "$work/mutations" "$work/prior"
"${bootstrap[@]}" "$plan" --apply > "$work/run"
cmp "$work/prior" "$work/mutations"
if MOCK_BILLING=ZZZZZZ-BBBBBB-CCCCCC "${bootstrap[@]}" "$plan" --apply > "$work/run" 2>&1; then exit 1; fi
rg -q 'billing drift' "$work/run"
cmp "$work/prior" "$work/mutations"

jq '.deletion_approval={TargetProject:"image-test",TargetProjectNumber:"2002",Namespace:"pulse-i",PublisherReview:"",RehearsalProject:"rehearsal-test",RehearsalProjectNumber:"2003",RehearsalReview:"separate-rehearsal"}' "$plan" > "$work/approval.json"
if "${bootstrap[@]}" "$work/approval.json" --apply > "$work/run" 2>&1; then exit 1; fi
cmp "$work/prior" "$work/mutations"
jq '.deletion_approval.PublisherReview="reviewed-target-creator-inventory"' "$work/approval.json" > "$work/reviewed.json"
"${bootstrap[@]}" "$work/reviewed.json" --apply > "$work/run"
[[ $(rg -c 'add-iam-policy-binding.*pulse_cloud_image_delete' "$work/mutations") == 1 ]]
rg -q 'add-iam-policy-binding image-test .*serviceAccount:cleaner@worker-test.*pulse_cloud_image_delete.*pulse-i-arm64-' "$work/mutations"
cp "$work/mutations" "$work/prior"
"${bootstrap[@]}" "$work/reviewed.json" --apply > "$work/run"
cmp "$work/prior" "$work/mutations"
printf 'Cloud bootstrap: offline preview, project/billing/API/IAM lost responses, drift checks, static grants, two independent deletion gates and no-op rerun passed.\n'
