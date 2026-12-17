#!/usr/bin/env bash
set -euo pipefail
umask 077

fail() { printf 'bootstrap-cloud: %s\n' "$*" >&2; exit 1; }
if [[ $# == 0 || $1 == --help ]]; then
  printf 'Usage: bash scripts/bootstrap-cloud.sh PLAN.json [--apply]\nPreview is offline. See docs/operator-setup.md.\n'
  exit 0
fi
[[ $# == 1 || ( $# == 2 && $2 == --apply ) ]] || fail 'expected PLAN.json [--apply]'
plan=$1 apply=${2:-}
command -v jq >/dev/null || fail 'jq is required'
field() { jq -er --arg key "$1" '.[$key] // "" | strings' "$plan"; }
image=$(field image_project) parent=$(field image_parent) billing=$(field image_billing)
worker=$(field worker_project) worker_number=$(field worker_project_number) zone=$(field zone) subnet=$(field subnet) owner=$(field owner)
prefix=$(field account_prefix)
project_re='^[a-z][a-z0-9-]{4,28}[a-z0-9]$'
id_re='^[1-9][0-9]{0,19}$'
[[ $image =~ $project_re && $worker =~ $project_re && $image != "$worker" && $worker_number =~ $id_re ]] || fail 'image and worker project identities must be distinct'
[[ $parent =~ ^(folder|organization)/[1-9][0-9]*$ && $billing =~ ^[0-9A-F]{6}-[0-9A-F]{6}-[0-9A-F]{6}$ ]] || fail 'invalid approved parent or billing account'
[[ $zone =~ ^[a-z]+(-[a-z]+)+[0-9]+-[a-z]$ && $subnet =~ ^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$ ]] || fail 'invalid worker zone or subnet'
[[ $owner =~ ^[A-Za-z0-9._-]{1,128}$ && $prefix =~ ^[a-z][a-z0-9-]{3,18}[a-z0-9]$ ]] || fail 'invalid owner or account prefix'
jq -e '
  (keys - ["image_project","image_parent","image_billing","worker_project","worker_project_number","zone","subnet","owner","account_prefix","preparation_principals","runtime_attach_principals"] | length) == 0 and
  ((.preparation_principals // []) | type == "array" and all(.[]; type == "string" and test("^((user|group|serviceAccount):[^[:space:],]+@[^[:space:],]+|principal(Set)?://iam\\.googleapis\\.com/projects/[0-9]+/locations/global/workloadIdentityPools/[^[:space:],]+)$") and (endswith("/*") | not))) and
  ((.runtime_attach_principals // []) | type == "array" and all(.[]; type == "string" and test("^(user|group|serviceAccount):[^[:space:],]+@[^[:space:],]+$")))
' "$plan" >/dev/null || fail 'unknown inputs or invalid reviewed principals'

region=${zone%-*}
account() { printf '%s-%s@%s.iam.gserviceaccount.com' "$prefix" "$1" "$worker"; }
prep=$(account prep) runtime=$(account run) build=$(account bake) canary=$(account check) guest=$(account guest)
state="$plan.pulse-state.json"
configuration="$plan.preparation.json"
number=''
marker='preview'

mutate() {
  printf '%q ' gcloud "$@" --quiet; printf '\n'
  if [[ -n $apply ]]; then gcloud "$@" --quiet >/dev/null || fail 'mutation not confirmed; rerun with the same plan and state'; fi
}
read_json() { gcloud "$@" --quiet --format=json || fail 'cannot read actual state'; }
maybe_read() {
  local result
  if result=$(gcloud "$@" --quiet --format=json 2>&1); then printf '%s\n' "$result"; return; fi
  if [[ $result == *'NOT_FOUND:'* || $result == *'HTTPError 404:'* ]]; then printf 'null\n'; return; fi
  fail 'cannot confirm absence; check the operator credentials and resource visibility'
}

write_file() {
  local destination=$1 temporary
  temporary=$(mktemp -- "$destination.XXXXXX")
  if ! cat >"$temporary" || ! mv -fT -- "$temporary" "$destination"; then
    rm -f -- "$temporary"
    fail "cannot write $destination"
  fi
}

pin() {
  local key=$1 id=$2 prior
  [[ $id =~ $id_re ]] || fail "missing numeric resource identity: $key"
  prior=$(jq -r --arg key "$key" '.ids[$key] // ""' "$state")
  [[ -z $prior || $prior == "$id" ]] || fail "resource identity drift: $key"
  if [[ -z $prior ]]; then jq --arg key "$key" --arg id "$id" '.ids[$key]=$id' "$state" | write_file "$state"; fi
}

expect_new() {
  local key=$1
  jq -e --arg key "$key" '(.ids[$key] // "") == ""' "$state" >/dev/null || fail "recorded resource is missing: $key"
}

if [[ -n $apply ]]; then
  command -v gcloud >/dev/null || fail 'gcloud is required for apply'
  command -v flock >/dev/null || fail 'flock is required for apply'
  export CLOUDSDK_CORE_LOG_HTTP=false
  exec 9>"$state.lock"
  flock -n 9 || fail 'another apply is using this plan'
  plan_hash=$(jq -cS . "$plan" | sha256sum | cut -d' ' -f1)
  if [[ ! -e $state ]]; then
    marker=$(od -An -N16 -tx1 /dev/urandom | tr -d ' \n')
    jq -n --arg plan "$plan_hash" --arg marker "$marker" '{plan:$plan,marker:$marker,ids:{}}' | write_file "$state"
  fi
  marker=$(jq -er --arg plan "$plan_hash" 'select(.plan == $plan) | .marker | select(test("^[0-9a-f]{32}$"))' "$state") || fail 'plan changed or bootstrap state is invalid'
  observed=$(read_json projects describe "$worker")
  jq -e --arg project "$worker" --arg number "$worker_number" '.projectId == $project and (.projectNumber|tostring) == $number and .lifecycleState == "ACTIVE"' <<<"$observed" >/dev/null || fail 'worker project identity drift'
  observed=$(maybe_read projects describe "$image")
  if [[ $observed == null ]]; then
    expect_new image
    mutate projects create "$image" "--${parent%/*}=${parent#*/}" "--labels=pulse-bootstrap=$marker"
    observed=$(read_json projects describe "$image")
  fi
  number=$(jq -er --arg project "$image" --arg parent "$parent" --arg marker "$marker" '
    select(.projectId == $project and .lifecycleState == "ACTIVE" and (.parent.type+"/"+(.parent.id|tostring)) == $parent and .labels["pulse-bootstrap"] == $marker) | .projectNumber | tostring
  ' <<<"$observed") || fail 'image project ownership, state, or parent not confirmed; no adoption'
  [[ $number != "$worker_number" ]] || fail 'image and worker project numbers must differ'
  pin image "$number"
  observed=$(read_json billing projects describe "$image")
  if ! jq -e --arg account "billingAccounts/$billing" '.billingEnabled == true and .billingAccountName == $account' <<<"$observed" >/dev/null; then
    jq -e '.billingEnabled == false and (.billingAccountName // "") == ""' <<<"$observed" >/dev/null || fail 'image billing drift'
    mutate billing projects link "$image" "--billing-account=$billing"
    observed=$(read_json billing projects describe "$image")
    jq -e --arg account "billingAccounts/$billing" '.billingEnabled == true and .billingAccountName == $account' <<<"$observed" >/dev/null || fail 'image billing not confirmed'
  fi
else
  printf 'Offline preview; no gcloud calls. Resource IDs and ownership are checked on apply.\n'
  mutate projects create "$image" "--${parent%/*}=${parent#*/}" "--labels=pulse-bootstrap=$marker"
  mutate billing projects link "$image" "--billing-account=$billing"
fi

enable() {
  local project=$1 api observed; shift
  local -a missing=()
  if [[ -n $apply ]]; then observed=$(read_json services list --enabled --project="$project"); fi
  for api in "$@"; do
    if [[ -z $apply ]] || ! jq -e --arg api "$api" 'any(.[]; .config.name == $api)' <<<"$observed" >/dev/null; then missing+=("$api"); fi
  done
  if ((${#missing[@]})); then mutate services enable "${missing[@]}" --project="$project"; fi
  if [[ -n $apply && ${#missing[@]} -gt 0 ]]; then
    observed=$(read_json services list --enabled --project="$project")
    for api in "$@"; do jq -e --arg api "$api" 'any(.[]; .config.name == $api)' <<<"$observed" >/dev/null || fail "API not confirmed: $api"; done
  fi
}
enable "$worker" compute.googleapis.com logging.googleapis.com iam.googleapis.com iamcredentials.googleapis.com
enable "$image" compute.googleapis.com storage.googleapis.com sts.googleapis.com

subnet_path="projects/$worker/regions/$region/subnetworks/$subnet"
if [[ -n $apply ]]; then
  observed=$(read_json compute networks subnets describe "$subnet" --region="$region" --project="$worker")
  subnet_id=$(jq -er --arg path "/$subnet_path" 'select(.selfLink | endswith($path)) | .id | tostring' <<<"$observed") || fail 'supplied subnet identity drift'
  pin subnet "$subnet_id"
  observed=$(read_json compute zones describe "$zone" --project="$worker")
  jq -e --arg zone "$zone" '.name == $zone and .status == "UP"' <<<"$observed" >/dev/null || fail 'selected worker zone is not UP'
  for shape in n4a-highcpu-2 n4d-highcpu-2; do
    observed=$(read_json compute machine-types describe "$shape" --zone="$zone" --project="$worker")
    jq -e --arg shape "$shape" '.name == $shape and .guestCpus == 2' <<<"$observed" >/dev/null || fail "fixed machine profile unavailable in this zone: $shape"
  done
  observed=$(read_json compute regions describe "$region" --project="$worker")
  jq -e '
    [.quotas[] | select(.metric == "PREEMPTIBLE_CPUS" and .limit > 0)] as $spot |
    if ($spot|length)>0 then any($spot[]; (.limit-.usage) >= 2)
    else any(.quotas[]; .metric == "CPUS" and (.limit-.usage) >= 2) end
  ' <<<"$observed" >/dev/null || fail 'regional quota does not currently allow a two-CPU Spot build; ask the worker project owner'
  observed=$(read_json resource-manager org-policies describe compute.trustedImageProjects --project="$worker" --effective)
  jq -e --arg candidate "projects/$image" '
    .constraint == "constraints/compute.trustedImageProjects" and
    (.listPolicy // {} | . as $policy | all([$candidate,"projects/ubuntu-os-cloud"][]; . as $project |
      ($policy.allValues // "") != "DENY" and
      all(($policy.deniedValues // [])[]; . != $project and . != ("is:"+$project) and (startswith("under:") | not)) and
      (($policy.allowedValues // []) | length == 0 or any(.[]; . == $project or . == ("is:"+$project)))))
  ' <<<"$observed" >/dev/null || fail 'trusted image policy does not confirm both image projects are permitted; ask the organization policy owner'
fi

principal_account() {
  local email=$1 name=${1%@*} observed id title="Pulse bootstrap $marker"
  if [[ -n $apply ]]; then
    observed=$(maybe_read iam service-accounts describe "$email" --project="$worker")
    if [[ $observed == null ]]; then
      expect_new "$name"
      mutate iam service-accounts create "$name" --project="$worker" "--display-name=$title"
      observed=$(read_json iam service-accounts describe "$email" --project="$worker")
    fi
    id=$(jq -er --arg email "$email" --arg worker "$worker" --arg title "$title" 'select(.email == $email and .projectId == $worker and .displayName == $title and .disabled != true) | .uniqueId | tostring' <<<"$observed") || fail "account ownership or state drift: $email"
    pin "$name" "$id"
  else
    mutate iam service-accounts create "$name" --project="$worker" "--display-name=$title"
  fi
}
for email in "$prep" "$runtime" "$build" "$canary" "$guest"; do principal_account "$email"; done

bucket="pulse-build-${marker}"
life='{"rule":[{"action":{"type":"Delete"},"condition":{"age":1,"matchesPrefix":["pulse-build/"]}}]}'
bucket_create() {
  local lifecycle=$1
  mutate storage buckets create "gs://$bucket" --project="$image" --location="$region" --uniform-bucket-level-access --public-access-prevention \
    --soft-delete-duration=0 "--labels=pulse-bootstrap=$marker" "--lifecycle-file=$lifecycle"
}
if [[ -n $apply ]]; then
  observed=$(maybe_read storage buckets describe "gs://$bucket" --raw --project="$image")
  if [[ $observed == null ]]; then
    jq -e '.bucket_created != true' "$state" >/dev/null || fail 'recorded input bucket is missing'
    lifecycle=$(mktemp)
    trap 'rm -f -- "$lifecycle"' EXIT
    printf '%s\n' "$life" >"$lifecycle"
    bucket_create "$lifecycle"
    observed=$(read_json storage buckets describe "gs://$bucket" --raw --project="$image")
  fi
  jq -e --arg name "$bucket" --arg number "$number" --arg marker "$marker" --arg region "${region^^}" --argjson life "$life" '
    .name == $name and (.projectNumber|tostring) == $number and .labels["pulse-bootstrap"] == $marker and (.location|ascii_upcase) == $region and
    .iamConfiguration.uniformBucketLevelAccess.enabled == true and .iamConfiguration.publicAccessPrevention == "enforced" and
    (.versioning.enabled // false) == false and (.softDeletePolicy.retentionDurationSeconds // "0" | tostring) == "0" and
    .lifecycle == $life and (.retentionPolicy // null) == null
  ' <<<"$observed" >/dev/null || fail 'build bucket ownership or private configuration not confirmed; no adoption'
  created=$(jq -er '.timeCreated | strings | select(length>0)' <<<"$observed") || fail 'build bucket creation identity missing'
  jq -e --arg created "$created" '(.bucket_created_at // $created) == $created' "$state" >/dev/null || fail 'build bucket identity drift'
  if ! jq -e '.bucket_created == true' "$state" >/dev/null; then
    jq --arg created "$created" '.bucket_created=true | .bucket_created_at=$created' "$state" | write_file "$state"
  fi
else
  printf 'Build bucket lifecycle: %s\n' "$life"
  bucket_create '<generated-lifecycle-file>'
fi

role() {
  local project=$1 name=$2 permissions=$3 observed title="Pulse bootstrap $marker"
  if [[ -n $apply ]]; then
    observed=$(maybe_read iam roles describe "$name" --project="$project")
    if [[ $observed != null ]]; then
      jq -e --arg title "$title" --arg permissions "$permissions" '.title == $title and .deleted != true and .stage == "GA" and ((.includedPermissions|sort) == ($permissions|split(",")|sort))' <<<"$observed" >/dev/null || fail "custom role drift: $name"
      return
    fi
  fi
  mutate iam roles create "$name" --project="$project" "--title=$title" --stage=GA "--permissions=$permissions"
}

binding() {
  local resource=$1 name=$2 project=$3 member=$4 role_name=$5 expression=$6; shift 6
  local -a prefix=() condition_args=()
  read -ra prefix <<<"$resource"
  local observed condition=None
  if [[ -n $expression ]]; then condition="^|^title=pulse_scope|expression=$expression"; fi
  if [[ $resource != 'compute networks subnets' ]]; then condition_args=("--condition=$condition"); fi
  if [[ -n $apply ]]; then
    observed=$(read_json "${prefix[@]}" get-iam-policy "$name" --project="$project" "$@")
    if jq -e --arg role "$role_name" --arg member "$member" --arg expression "$expression" '
      any(.bindings[]?; .role == $role and (.members | index($member)) != null and (.condition.expression // "") != $expression)
    ' <<<"$observed" >/dev/null; then fail "binding drift: $role_name for $member"; fi
    if jq -e --arg role "$role_name" --arg member "$member" --arg expression "$expression" '
      any(.bindings[]?; .role == $role and (.members | index($member)) != null and (.condition.expression // "") == $expression)
    ' <<<"$observed" >/dev/null; then return; fi
  fi
  mutate "${prefix[@]}" add-iam-policy-binding "$name" --project="$project" "--member=$member" "--role=$role_name" "${condition_args[@]}" "$@"
}

grant() { binding projects "$1" "$1" "serviceAccount:$2" "projects/$1/roles/$3" "$4"; }
typed() { printf "(resource.type == 'compute.googleapis.com/%s' && resource.name.startsWith('projects/%s/%s'))" "$1" "$2" "$3"; }
guest_scope() { printf '%s || %s' "$(typed Instance "$worker" "zones/$zone/instances/$1")" "$(typed Disk "$worker" "zones/$zone/disks/$1")"; }
worker_scope=$(guest_scope pulse-w-)
prepare_scope="$(guest_scope pulse-bake-) || $(guest_scope pulse-canary-)"
images_scope="$(typed Image "$image" global/images/pulse-i-arm64-) || $(typed Image "$image" global/images/pulse-i-amd64-)"
setters=compute.instances.setLabels,compute.instances.setMetadata,compute.instances.setServiceAccount,compute.disks.setLabels
resources=compute.instances.get,compute.instances.delete,compute.disks.get,compute.disks.delete
role "$worker" pulse_cloud_insert compute.instances.create,compute.disks.create,compute.zoneOperations.get
role "$worker" pulse_cloud_runtime_list compute.instances.list
role "$worker" pulse_cloud_worker "$resources,$setters"
role "$worker" pulse_cloud_prepare "$resources,$setters,compute.disks.useReadOnly,compute.instances.stop,compute.instances.getSerialPortOutput"
role "$worker" pulse_cloud_subnet compute.subnetworks.use
role "$image" pulse_cloud_image_list compute.images.list
role "$image" pulse_cloud_image_boot compute.images.get,compute.images.useReadOnly
role "$image" pulse_cloud_image_create compute.images.create,compute.globalOperations.get
role "$image" pulse_cloud_image_publish compute.images.setLabels
role "$image" pulse_cloud_input storage.objects.create,storage.objects.get,storage.objects.delete

grant "$worker" "$runtime" pulse_cloud_runtime_list ''
for caller in "$runtime" "$prep"; do
  grant "$worker" "$caller" pulse_cloud_insert ''
  binding 'compute networks subnets' "$subnet" "$worker" "serviceAccount:$caller" "projects/$worker/roles/pulse_cloud_subnet" '' --region="$region"
  grant "$image" "$caller" pulse_cloud_image_boot "$images_scope"
  grant "$image" "$caller" pulse_cloud_image_list ''
done
binding 'iam service-accounts' "$guest" "$worker" "serviceAccount:$runtime" roles/iam.serviceAccountUser ''
for identity in "$build" "$canary"; do
  binding 'iam service-accounts' "$identity" "$worker" "serviceAccount:$prep" roles/iam.serviceAccountUser ''
done
grant "$worker" "$runtime" pulse_cloud_worker "$worker_scope"
grant "$worker" "$prep" pulse_cloud_prepare "$prepare_scope"
grant "$image" "$prep" pulse_cloud_image_create ''
grant "$image" "$prep" pulse_cloud_image_publish "$images_scope"
binding 'storage buckets' "gs://$bucket" "$image" "serviceAccount:$prep" "projects/$image/roles/pulse_cloud_input" ''
while IFS= read -r member; do
  identity_role=roles/iam.serviceAccountTokenCreator
  if [[ $member == principal* ]]; then identity_role=roles/iam.workloadIdentityUser; fi
  binding 'iam service-accounts' "$prep" "$worker" "$member" "$identity_role" ''
done < <(jq -r '.preparation_principals // [] | unique[]' "$plan")
while IFS= read -r member; do
  binding 'iam service-accounts' "$runtime" "$worker" "$member" roles/iam.serviceAccountUser ''
done < <(jq -r '.runtime_attach_principals // [] | unique[]' "$plan")

printf 'Serving identity: %s (configure runtime ADC, HTTPS, collector and restricted log views separately).\n' "$runtime"
if [[ -n $apply ]]; then
  result=$(jq -n --arg owner "$owner" --arg worker "$worker" --arg worker_number "$worker_number" --arg zone "$zone" --arg subnet "$subnet_path" \
    --arg image "$image" --arg number "$number" --arg bucket "$bucket" --arg prep "$prep" --arg guest "$guest" --arg build "$build" --arg canary "$canary" '
    {owner:$owner,project:$worker,"project-number":$worker_number,zone:$zone,subnet:$subnet,"image-project":$image,"image-project-number":$number,
      "build-bucket":$bucket,"preparation-account":$prep,"guest-account":$guest,"build-account":$build,"canary-account":$canary}
  ')
  if [[ ! -e $configuration ]]; then printf '%s\n' "$result" | write_file "$configuration"; fi
  [[ $(cat "$configuration") == "$result" ]] || fail 'generated preparation config was edited; move it aside and reapply'
  printf 'Preparation configuration: %s\n' "$configuration"
fi
