#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname "$0")/.."
work=$(mktemp -d)
trap 'rm -rf -- "$work"' EXIT
export MOCK_DIR=$work
export PATH="$work:$PATH"
cat > "$work/plan.json" <<'JSON'
{
  "image_project":"image-test", "image_parent":"folder/123", "image_billing":"AAAAAA-BBBBBB-CCCCCC",
  "worker_project":"worker-test", "worker_project_number":"1001", "zone":"us-central1-a", "subnet":"pulse-subnet",
  "owner":"pulse-owner", "account_prefix":"pulse-test", "preparation_principals":["user:operator@example.test", "principal://iam.googleapis.com/projects/7777/locations/global/workloadIdentityPools/approved/subject/test"],
  "runtime_attach_principals":["user:host-owner@example.test"]
}
JSON
cat > "$work/gcloud" <<'MOCK'
#!/usr/bin/env bash
set -euo pipefail
printf '%s\n' "$*" >> "$MOCK_DIR/calls"
[[ ${CLOUDSDK_CORE_LOG_HTTP:-} == false ]]
arg() { local value; for value in "$@"; do if [[ $value == "$wanted="* ]]; then printf '%s' "${value#*=}"; return; fi; done; }
project=$(wanted=--project arg "$@")
load() { if [[ -f $MOCK_DIR/$1 ]]; then cat "$MOCK_DIR/$1"; else printf 'NOT_FOUND: mock %s\n' "$1" >&2; exit 1; fi; }
mutated() {
  printf '%s\n' "$*" >> "$MOCK_DIR/mutations"
  if [[ -f "$MOCK_DIR/lose" && $* == "$(cat "$MOCK_DIR/lose")"* ]]; then
    rm -- "$MOCK_DIR/lose"
    printf 'mock lost reply\n' >&2
    exit 1
  fi
}
case "$1 $2 $3" in
  'projects describe worker-test') printf '%s\n' '{"projectId":"worker-test","projectNumber":"1001","lifecycleState":"ACTIVE"}' ;;
  'projects describe image-test') load image ;;
  'projects create image-test')
    [[ $(wanted=--folder arg "$@") == 123 ]]
    marker=$(wanted=--labels arg "$@"); marker=${marker#pulse-bootstrap=}
    jq -n --arg marker "$marker" '{projectId:"image-test",projectNumber:"2002",lifecycleState:"ACTIVE",parent:{type:"folder",id:"123"},labels:{"pulse-bootstrap":$marker}}' > "$MOCK_DIR/image"
    mutated "$@" ;;
  'billing projects describe') if [[ -f $MOCK_DIR/billing ]]; then load billing; else printf '%s\n' '{"billingEnabled":false}'; fi ;;
  'billing projects link')
    jq -n --arg account "billingAccounts/$(wanted=--billing-account arg "$@")" '{billingEnabled:true,billingAccountName:$account}' > "$MOCK_DIR/billing"
    mutated "$@" ;;
  'services list --enabled')
    if [[ -f $MOCK_DIR/apis-$project ]]; then load "apis-$project"; else printf '[]\n'; fi ;;
  'services enable '*)
    file="$MOCK_DIR/apis-$project"
    for value in "${@:3}"; do [[ $value == *.googleapis.com ]] && printf '%s\n' "$value" || true; done | jq -Rn '[inputs | {config:{name:.}}]' > "$file"
    mutated "$@" ;;
  'compute networks subnets')
    if [[ $4 == describe ]]; then printf '%s\n' '{"id":"3003","selfLink":"https://compute.googleapis.com/compute/v1/projects/worker-test/regions/us-central1/subnetworks/pulse-subnet"}'; else
      resource="subnet-$5"; method=$4
    fi ;;
  'compute zones describe') printf '%s\n' '{"name":"us-central1-a","status":"UP"}' ;;
  'compute machine-types describe') jq -n --arg shape "$4" '{name:$shape,guestCpus:2}' ;;
  'compute regions describe') printf '%s\n' '{"quotas":[{"metric":"PREEMPTIBLE_CPUS","limit":8,"usage":4}]}' ;;
  'resource-manager org-policies describe')
    if [[ -f $MOCK_DIR/deny-image ]]; then
      printf '%s\n' '{"constraint":"constraints/compute.trustedImageProjects","listPolicy":{"deniedValues":["projects/image-test"]}}'
    else
      printf '%s\n' '{"constraint":"constraints/compute.trustedImageProjects","listPolicy":{"allowedValues":["projects/image-test","projects/ubuntu-os-cloud"]}}'
    fi ;;
  'iam service-accounts describe') load "account-${4%@*}" ;;
  'iam service-accounts create')
    jq -n --arg email "$4@$project.iam.gserviceaccount.com" --arg name "$(wanted=--display-name arg "$@")" --arg project "$project" --arg id "9$(printf %s "$4" | cksum | cut -d' ' -f1)" \
      '{email:$email,displayName:$name,projectId:$project,uniqueId:$id}' > "$MOCK_DIR/account-$4"
    mutated "$@" ;;
  'iam roles describe') load "role-$project-$4" ;;
  'iam roles create')
    jq -n --arg name "$(wanted=--title arg "$@")" --arg permissions "$(wanted=--permissions arg "$@")" '{title:$name,stage:"GA",includedPermissions:($permissions|split(","))}' > "$MOCK_DIR/role-$project-$4"
    mutated "$@" ;;
  'storage buckets describe') load "bucket-${4#gs://}" ;;
  'storage buckets create')
    [[ $project == image-test && $(wanted=--soft-delete-duration arg "$@") == 0 && " $* " == *' --uniform-bucket-level-access --public-access-prevention '* ]]
    marker=$(wanted=--labels arg "$@"); marker=${marker#pulse-bootstrap=}
    jq -n --arg bucket "${4#gs://}" --arg marker "$marker" --slurpfile life "$(wanted=--lifecycle-file arg "$@")" \
      '{name:$bucket,projectNumber:"2002",location:"US-CENTRAL1",timeCreated:"2026-12-17T00:00:00.000Z",labels:{"pulse-bootstrap":$marker},iamConfiguration:{uniformBucketLevelAccess:{enabled:true},publicAccessPrevention:"enforced"},lifecycle:$life[0]}' > "$MOCK_DIR/bucket-${4#gs://}"
    mutated "$@" ;;
  'projects get-iam-policy '*|'projects add-iam-policy-binding '*) resource="project-$3"; method=$2 ;;
  'iam service-accounts get-iam-policy'|'iam service-accounts add-iam-policy-binding') resource="service-${4%@*}"; method=$3 ;;
  'storage buckets get-iam-policy'|'storage buckets add-iam-policy-binding') resource="policy-${4#gs://}"; method=$3 ;;
  *) printf 'unexpected mock gcloud %s\n' "$*" >&2; exit 2 ;;
esac
if [[ ${method:-} == get-iam-policy || ${method:-} == add-iam-policy-binding ]]; then
  policy="$MOCK_DIR/iam-$resource"
  [[ -f $policy ]] || printf '%s\n' '{"bindings":[]}' > "$policy"
  if [[ $method == get-iam-policy ]]; then cat "$policy"; exit 0; fi
  member=$(wanted=--member arg "$@") role=$(wanted=--role arg "$@") condition=$(wanted=--condition arg "$@")
  if [[ $condition == *'|expression='* ]]; then condition=${condition#*|expression=}; else condition=''; fi
  jq --arg member "$member" --arg role "$role" --arg condition "$condition" \
    '.bindings += [{role:$role,members:[$member]} + (if $condition != "" then {condition:{expression:$condition}} else {} end)]' "$policy" > "$policy.tmp"
  mv -- "$policy.tmp" "$policy"
  mutated "$@"
fi
MOCK
chmod +x "$work/gcloud"
plan="$work/plan.json"
bash scripts/bootstrap-cloud.sh "$plan" > "$work/preview"
[[ ! -e $work/calls && ! -e $plan.pulse-state.json ]]
rg -q '^Offline preview' "$work/preview"

for step in 'projects create' 'billing projects link' 'services enable' 'iam service-accounts create' 'storage buckets create' 'iam roles create' 'projects add-iam-policy-binding'; do
  printf '%s\n' "$step" > "$work/lose"
  if bash scripts/bootstrap-cloud.sh "$plan" --apply > "$work/apply" 2>&1; then
    printf 'Expected failure after mutation: %s\n' "$step" >&2; exit 1
  fi
  [[ ! -e $work/lose && ! -e $plan.preparation.json ]] || { cat "$work/apply" >&2; exit 1; }
  rg -q 'mutation not confirmed' "$work/apply"
done
bash scripts/bootstrap-cloud.sh "$plan" --apply > "$work/apply"
config="$plan.preparation.json"
bucket=$(jq -er '."build-bucket"' "$config")
jq -e --arg bucket "$bucket" '.project == "worker-test" and ."project-number" == "1001" and ."image-project" == "image-test" and ."image-project-number" == "2002" and
  .subnet == "projects/worker-test/regions/us-central1/subnetworks/pulse-subnet" and ."canary-account" != ."build-account" and ."canary-account" != ."guest-account" and
  ."build-bucket" == $bucket and (has("serial-view") or has("guest-endpoint") or has("collector") | not)' "$config" >/dev/null
[[ $(stat -c '%a' "$config") == 600 && $(rg -c '^projects create' "$work/mutations") == 1 && $(rg -c '^storage buckets create' "$work/mutations") == 1 && $(rg -c '^iam service-accounts create' "$work/mutations") == 5 ]]
rg -q '^storage buckets add-iam-policy-binding .*--member=serviceAccount:pulse-test-prep@worker-test.*--role=projects/image-test/roles/pulse_cloud_input' "$work/mutations"
rg -q '^iam service-accounts add-iam-policy-binding .*--member=principal://.*--role=roles/iam.workloadIdentityUser' "$work/mutations"
rg -q '^iam roles create pulse_cloud_input .*--permissions=storage.objects.create,storage.objects.get,storage.objects.delete' "$work/mutations"
rg -q '^services enable compute.googleapis.com storage.googleapis.com sts.googleapis.com --project=image-test' "$work/mutations"
if rg -q ' instances |firewall|logging views|roles/logging.viewer|service-accounts keys|roles/(owner|editor|storage.admin)' "$work/mutations"; then exit 1; fi
before=$(sha256sum "$work/mutations" "$config")
bash scripts/bootstrap-cloud.sh "$plan" --apply > "$work/reapply"
[[ $(sha256sum "$work/mutations" "$config") == "$before" ]]

touch "$work/deny-image"
if bash scripts/bootstrap-cloud.sh "$plan" --apply > "$work/apply" 2>&1; then exit 1; fi
rg -q 'trusted image policy does not confirm' "$work/apply"
rm -- "$work/deny-image"

jq '.projectNumber="2999"' "$work/image" > "$work/drift"
mv "$work/drift" "$work/image"
if bash scripts/bootstrap-cloud.sh "$plan" --apply > "$work/apply" 2>&1; then exit 1; fi
rg -q 'resource identity drift' "$work/apply"
cp "$plan" "$work/foreign-plan.json"
if bash scripts/bootstrap-cloud.sh "$work/foreign-plan.json" --apply > "$work/apply" 2>&1; then exit 1; fi
rg -q 'no adoption' "$work/apply"
[[ $(sha256sum "$work/mutations" "$config") == "$before" ]]
printf 'PASS: fresh cloud bootstrap, private bucket and principal scoping, lost replies, drift, no adoption, no-op reapply.\n'
