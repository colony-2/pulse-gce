#!/usr/bin/env bash
set -euo pipefail

fail() { printf 'bootstrap-cloud: %s\n' "$*" >&2; exit 1; }
if [[ $# == 0 || $1 == --help ]]; then
  printf 'Usage: bash scripts/bootstrap-cloud.sh PLAN.json [--apply]\nPreview is offline. Review docs/cloud-mode.md before apply.\n'
  exit 0
fi
[[ $# == 1 || ( $# == 2 && $2 == --apply ) ]] || fail 'expected PLAN.json [--apply]'
plan=$1 apply=${2:-}
command -v jq >/dev/null || fail 'jq is required'
field() { jq -er --arg key "$1" '.[$key] // "" | if type == "string" then . else error("expected string") end' "$plan"; }

image=$(field image_project) number=$(field image_project_number) parent=$(field image_parent) billing=$(field image_billing)
worker=$(field worker_project) worker_number=$(field worker_project_number) zone=$(field zone) subnet=$(field subnet)
runtime=$(field runtime_adc) prep=$(field preparation_adc) cleaner=$(field cleanup_adc)
guest=$(field worker_account) build=$(field build_account)
serial=$(field serial_view) preemption=$(field preemption_view)
serial_review=$(field serial_source_review)
project_re='^[a-z][a-z0-9-]{4,28}[a-z0-9]$'
id_re='^[1-9][0-9]{0,19}$'
for project in "$image" "$worker"; do [[ $project =~ $project_re ]] || fail 'invalid project ID'; done
[[ $image != "$worker" && ( -z $number || $number =~ $id_re ) && $worker_number =~ $id_re && $worker_number != "$number" ]] || fail 'worker and image project identities must be distinct'
[[ $parent =~ ^(folder|organization)/[1-9][0-9]*$ && $billing =~ ^[0-9A-F]{6}-[0-9A-F]{6}-[0-9A-F]{6}$ ]] || fail 'invalid approved parent or billing account'
[[ $zone =~ ^[a-z]+(-[a-z]+)+[0-9]+-[a-z]$ && $subnet =~ ^[a-z]([a-z0-9-]{0,61}[a-z0-9])?$ ]] || fail 'invalid worker zone or subnet'
region=${zone%-*}
for account in "$runtime" "$prep" "$cleaner" "$guest" "$build"; do
  [[ $account =~ ^[a-z][a-z0-9-]{4,28}[a-z0-9]@([a-z][a-z0-9-]{4,28}[a-z0-9])\.iam\.gserviceaccount\.com$ ]] || fail 'invalid existing service account email'
done
[[ $(printf '%s\n' "$runtime" "$prep" "$cleaner" "$guest" "$build" | sort -u | wc -l) == 5 ]] || fail 'all caller and guest identities must be distinct'
view_re='^projects/[a-z0-9-]+/locations/[a-z0-9-]+/buckets/[A-Za-z0-9_-]+/views/[A-Za-z0-9_-]+$'
for view in "$serial" "$preemption"; do
  [[ $view =~ $view_re && $view != */_AllLogs && $view != */_Default ]] || fail 'full dedicated log view names required'
done
[[ $serial != "$preemption" ]] || fail 'serial and preemption views must be distinct'
delete=false
if jq -e 'has("deletion_approval")' "$plan" >/dev/null; then
  jq -e --arg image "$image" --arg number "$number" '
    .deletion_approval | .TargetProject == $image and .TargetProjectNumber == $number
    and ($number | length > 0) and .Namespace == "pulse-i"
    and (.PublisherReview | type == "string" and test("[^[:space:]]"))
    and (.RehearsalReview | type == "string" and test("[^[:space:]]"))
    and .PublisherReview != .RehearsalReview
    and (.RehearsalProject | test("^[a-z][a-z0-9-]{4,28}[a-z0-9]$")) and .RehearsalProject != $image
    and (.RehearsalProjectNumber | test("^[1-9][0-9]{0,19}$")) and .RehearsalProjectNumber != $number
  ' "$plan" >/dev/null || fail 'both independent deletion approvals are required; no changes made'
  delete=true
fi

if [[ -n $apply ]]; then
  command -v gcloud >/dev/null || fail 'gcloud is required for apply'
  export CLOUDSDK_CORE_LOG_HTTP=false
fi
mutate() {
  printf '%q ' gcloud "$@" --quiet; printf '\n'
  if [[ -n $apply ]]; then gcloud "$@" --quiet >/dev/null || fail 'mutation not confirmed; rerun after checking actual state'; fi
}
read_json() { gcloud "$@" --quiet --format=json || fail 'cannot read actual state; no assumption of absence'; }
exists_or_missing() {
  local result
  if result=$(gcloud "$@" --quiet --format=json 2>&1); then printf '%s\n' "$result"; return; fi
  if [[ $result == *'NOT_FOUND:'* ]]; then printf 'null\n'; return; fi
  fail 'cannot read actual state; no assumption of absence'
}

if [[ -n $apply ]]; then
  observed=$(read_json projects describe "$worker")
  jq -e --arg project "$worker" --arg number "$worker_number" '.projectId == $project and (.projectNumber|tostring) == $number and .lifecycleState == "ACTIVE"' <<<"$observed" >/dev/null || fail 'worker project identity drift'
  for account in "$runtime" "$prep" "$cleaner" "$guest" "$build"; do
    home=${account#*@}; home=${home%.iam.gserviceaccount.com}
    observed=$(read_json iam service-accounts describe "$account" --project="$home")
    identity=$(jq -er --arg email "$account" '.account_ids[$email] | strings' "$plan") || fail 'supply reviewed unique IDs for all five existing service accounts'
    jq -e --arg email "$account" --arg id "$identity" --arg project "$home" '.email == $email and (.uniqueId|tostring) == $id and .projectId == $project and .disabled != true' <<<"$observed" >/dev/null || fail 'service account identity drift'
  done
  observed=$(read_json compute networks subnets describe "$subnet" --region="$region" --project="$worker")
  jq -e --arg path "/projects/$worker/regions/$region/subnetworks/$subnet" '.selfLink | endswith($path)' <<<"$observed" >/dev/null || fail 'subnet identity drift'
  observed=$(exists_or_missing projects describe "$image")
  if [[ $observed == null ]]; then
    [[ -z $number ]] || fail 'reviewed image project is missing'
    mutate projects create "$image" "--${parent%/*}=${parent#*/}"
    printf 'Review the assigned image project number, add it to the plan, then rerun. No grants applied.\n'
    exit 0
  fi
  [[ -n $number ]] || fail 'confirm the assigned image project number and rerun'
  jq -e --arg project "$image" --arg number "$number" --arg parent "$parent" '.projectId == $project and (.projectNumber|tostring) == $number and .lifecycleState == "ACTIVE" and (.parent.type+"/"+(.parent.id|tostring)) == $parent' <<<"$observed" >/dev/null || fail 'image project identity or parent drift'
  observed=$(read_json billing projects describe "$image")
  if ! jq -e --arg account "billingAccounts/$billing" '.billingEnabled == true and .billingAccountName == $account' <<<"$observed" >/dev/null; then
    jq -e '.billingEnabled == false and (.billingAccountName // "") == ""' <<<"$observed" >/dev/null || fail 'image billing drift'
    mutate billing projects link "$image" "--billing-account=$billing"
  fi
  observed=$(read_json services list --enabled --project="$image")
  if ! jq -e 'any(.[]; .config.name == "compute.googleapis.com")' <<<"$observed" >/dev/null; then
    mutate services enable compute.googleapis.com --project="$image"
  fi
  observed=$(read_json services list --enabled --project="$worker")
  jq -e 'any(.[]; .config.name == "compute.googleapis.com") and any(.[]; .config.name == "logging.googleapis.com")' <<<"$observed" >/dev/null || fail 'worker project must already have Compute and Logging enabled'
else
  printf 'Offline preview: no gcloud calls. All identities, APIs, policies and approval records are checked before grants during apply.\n'
  if [[ -z $number ]]; then mutate projects create "$image" "--${parent%/*}=${parent#*/}"; fi
  mutate billing projects link "$image" "--billing-account=$billing"
  mutate services enable compute.googleapis.com --project="$image"
fi

role() {
  local project=$1 name=$2 permissions=$3 observed
  if [[ -n $apply ]]; then
    observed=$(exists_or_missing iam roles describe "$name" --project="$project")
    if [[ $observed != null ]]; then
      jq -e --arg permissions "$permissions" '.deleted != true and .stage == "GA" and ((.includedPermissions|sort) == ($permissions|split(",")|sort))' <<<"$observed" >/dev/null || fail "custom role drift: $name"
      return
    fi
  fi
  mutate iam roles create "$name" --project="$project" "--title=$name" --stage=GA "--permissions=$permissions"
}
binding() {
  local resource=$1 name=$2 project=$3 principal=$4 role_name=$5 expression=$6; shift 6
  local -a prefix=() condition_args=()
  read -ra prefix <<<"$resource"
  local observed condition=None
  if [[ -n $expression ]]; then condition="^|^title=pulse_scope|expression=$expression"; fi
  if [[ $resource != 'compute networks subnets' ]]; then condition_args=("--condition=$condition"); fi
  if [[ -n $apply ]]; then
    observed=$(read_json "${prefix[@]}" get-iam-policy "$name" --project="$project" "$@")
    if jq -e --arg role "$role_name" --arg member "serviceAccount:$principal" --arg expression "$expression" '
      any(.bindings[]?; .role == $role and (.members | index($member)) != null and (.condition.expression // "") != $expression)
    ' <<<"$observed" >/dev/null; then fail "binding drift: $role_name for $principal"; fi
    if jq -e --arg role "$role_name" --arg member "serviceAccount:$principal" --arg expression "$expression" '
      any(.bindings[]?; .role == $role and (.members | index($member)) != null and (.condition.expression // "") == $expression)
    ' <<<"$observed" >/dev/null; then return; fi
  fi
  mutate "${prefix[@]}" add-iam-policy-binding "$name" --project="$project" "--member=serviceAccount:$principal" "--role=$role_name" "${condition_args[@]}" "$@"
}
grant() { binding projects "$1" "$1" "$2" "projects/$1/roles/$3" "$4"; }
typed() { printf "(resource.type == 'compute.googleapis.com/%s' && resource.name.startsWith('projects/%s/%s'))" "$1" "$2" "$3"; }
guest_scope() {
  local project=$1 prefix=$2
  printf '%s || %s' "$(typed Instance "$project" "zones/$zone/instances/$prefix")" "$(typed Disk "$project" "zones/$zone/disks/$prefix")"
}
worker_scope=$(guest_scope "$worker" pulse-w-)
bake_scope=$(guest_scope "$worker" pulse-bake-)
canary_scope=$(guest_scope "$worker" pulse-canary-)
images_scope="$(typed Image "$image" global/images/pulse-i-arm64-) || $(typed Image "$image" global/images/pulse-i-amd64-)"

insert=compute.instances.create,compute.disks.create,compute.zoneOperations.get
setters=compute.instances.setLabels,compute.instances.setMetadata,compute.instances.setServiceAccount,compute.disks.setLabels
resources=compute.instances.get,compute.instances.delete,compute.disks.get,compute.disks.delete
role "$worker" pulse_cloud_insert "$insert"
role "$worker" pulse_cloud_runtime_list compute.instances.list
role "$worker" pulse_cloud_worker "$resources,$setters"
role "$worker" pulse_cloud_prepare "$resources,$setters,compute.disks.useReadOnly,compute.instances.stop,compute.instances.getSerialPortOutput"
role "$worker" pulse_cloud_subnet compute.subnetworks.use
role "$image" pulse_cloud_image_list compute.images.list
role "$image" pulse_cloud_image_boot compute.images.get,compute.images.useReadOnly
role "$image" pulse_cloud_image_create compute.images.create,compute.globalOperations.get
role "$image" pulse_cloud_image_publish compute.images.setLabels
role "$image" pulse_cloud_image_read compute.images.get
role "$image" pulse_cloud_image_operation compute.globalOperations.get
role "$image" pulse_cloud_image_delete compute.images.delete

grant "$worker" "$runtime" pulse_cloud_runtime_list ''
for caller in "$runtime" "$prep"; do
  grant "$worker" "$caller" pulse_cloud_insert ''
  binding 'compute networks subnets' "$subnet" "$worker" "$caller" "projects/$worker/roles/pulse_cloud_subnet" '' --region="$region"
  home=${guest#*@}; home=${home%.iam.gserviceaccount.com}
  binding 'iam service-accounts' "$guest" "$home" "$caller" roles/iam.serviceAccountUser ''
  grant "$image" "$caller" pulse_cloud_image_boot "$images_scope"
done
home=${build#*@}; home=${home%.iam.gserviceaccount.com}
binding 'iam service-accounts' "$build" "$home" "$prep" roles/iam.serviceAccountUser ''
grant "$worker" "$runtime" pulse_cloud_worker "$worker_scope"
grant "$worker" "$prep" pulse_cloud_prepare "$bake_scope || $canary_scope"
grant "$image" "$runtime" pulse_cloud_image_list ''
grant "$image" "$prep" pulse_cloud_image_create ''
grant "$image" "$prep" pulse_cloud_image_publish "$images_scope"
grant "$image" "$cleaner" pulse_cloud_image_list ''
grant "$image" "$cleaner" pulse_cloud_image_read "$images_scope"
grant "$image" "$cleaner" pulse_cloud_image_operation ''
if $delete; then
  grant "$image" "$cleaner" pulse_cloud_image_delete "$images_scope"
else
  printf 'Withheld target delete binding: target publisher and isolated final-role rehearsal approvals required.\n'
fi

log_view() {
  local view=$1 log_id=$2 project location bucket name unused observed expected
  IFS=/ read -r unused project unused location unused bucket unused name <<<"$view"
  expected="source(\"projects/$worker\") AND resource.type = \"gce_instance\" AND log_id(\"$log_id\")"
  if [[ -n $apply ]]; then
    observed=$(read_json logging views describe "$name" --project="$project" --location="$location" --bucket="$bucket")
    jq -e --arg filter "$expected" --arg name "$view" '.name == $name and .filter == $filter' <<<"$observed" >/dev/null || fail 'log view name or source filter drift'
  fi
  binding 'logging views' "$name" "$project" "$runtime" roles/logging.viewAccessor '' --location="$location" --bucket="$bucket"
}
if [[ -n ${serial_review//[[:space:]]/} ]]; then
  log_view "$serial" serialconsole.googleapis.com/serial_port_1_output
  log_view "$preemption" cloudaudit.googleapis.com/system_event
else
  printf 'Withheld log view access: exclusive source and retained inputs review required.\n'
fi
