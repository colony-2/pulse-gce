# Cloud-backed Pulse GCE

Cloud mode is opt-in: set `image-project` to a dedicated GCE project distinct
from the Pulse-only worker project. `project`, `project-number`, `zone`, and
`owner` must agree on all hosts. `server` and inspection also need `serial-view`;
configure `preemption-view` for matching system-event diagnostics. Use full
`projects/…/locations/…/buckets/…/views/…` names, never a project-wide reader.
Legacy mode (no `image-project`) keeps its existing journal and activated pair.
Do not delete that journal during cutover.

## Baseline first

This runbook does not authorize cloud calls, charges, IAM changes, or probes.
Before tightening any grants, obtain a separate, bounded authorization for the
existing deployment. Run legacy `setup`/`upgrade --authorize-image-preparation`
and `server`, then an authorized lease on each native architecture. Save signed
guest identity, the numeric disk source image ID, lease execution/exit, and exact
resource cleanup evidence. Diagnose failures on the baseline before changing
policy. Mock and loopback successes do not establish this baseline.

For the candidate, first use disposable authorized worker and image scopes and
the intended final roles. Verify build and exact boot on ARM64 and AMD64; test
insert-time dependencies independently of direct metadata/label setters. Verify
authorized calls and genuine IAM denials (not missing resources or application
refusals), including image mutations from runtime, publication/delete separation,
unrelated names/projects, disk and operation list denial, and no permissions on
attached guest accounts. Only then test target cutover with regular admission
closed, remove the legacy/temporary overlaps, and repeat the exact-boot checks.
Reopen only after the final roles and independent log/preemption checks pass.
Restore the proven legacy configuration or keep admission closed if they fail.

## Preview and apply bootstrap

Supply a reviewed JSON plan, with real IDs instead of the examples:

```json
{
  "image_project": "pulse-images-example",
  "image_project_number": "",
  "image_parent": "folder/123456789",
  "image_billing": "AAAAAA-BBBBBB-CCCCCC",
  "worker_project": "pulse-workers-example",
  "worker_project_number": "123456789012",
  "zone": "us-central1-a",
  "subnet": "pulse-workers",
  "runtime_adc": "pulse-runtime@pulse-workers-example.iam.gserviceaccount.com",
  "preparation_adc": "pulse-preparation@pulse-workers-example.iam.gserviceaccount.com",
  "cleanup_adc": "pulse-cleanup@pulse-workers-example.iam.gserviceaccount.com",
  "worker_account": "pulse-worker-vm@pulse-workers-example.iam.gserviceaccount.com",
  "build_account": "pulse-build-vm@pulse-workers-example.iam.gserviceaccount.com",
  "account_ids": {
    "pulse-runtime@pulse-workers-example.iam.gserviceaccount.com": "101",
    "pulse-preparation@pulse-workers-example.iam.gserviceaccount.com": "102",
    "pulse-cleanup@pulse-workers-example.iam.gserviceaccount.com": "103",
    "pulse-worker-vm@pulse-workers-example.iam.gserviceaccount.com": "104",
    "pulse-build-vm@pulse-workers-example.iam.gserviceaccount.com": "105"
  },
  "serial_view": "projects/example-logs/locations/global/buckets/workers/views/pulse-serial",
  "preemption_view": "projects/example-logs/locations/global/buckets/workers/views/pulse-preemption"
}
```

Run `bash scripts/bootstrap-cloud.sh PLAN.json` to print a plan without using
`gcloud`. After review and authorization, run it with `--apply`. With an empty
image project number it can create the named project but stops before grants.
Review the assigned project number and parent, record them in the plan, and
rerun. Existing identities are checked by project, email and unique ID, not
created or adopted from a name alone. Compute and Logging must already be
available in the worker project. Configure trusted-image/cross-project disk
policies, quota, private subnet/routing and ADC for the already named callers
separately; the helper does not grant impersonation or make credentials.

An unconfirmed write stops apply. Review actual state and rerun with the same
approved plan, not a new name. The bootstrap reads identities, parent, billing,
API enablement, role permissions and bindings before applying missing steps.
It stops on known drift and does not remove legacy or unexpected grants. Review
effective access, including inherited grants, separately. No role is edited per
publish, launch, or cleanup.

| Caller | Intended steady state |
| --- | --- |
| Runtime | Worker insert dependencies, zonal operation GET and worker inventory in the Pulse-only worker project; direct worker VM/disk actions conditioned on type and name; named subnet and worker `actAs`; image list in the image project and conditioned image get/use; only the reviewed log views. No disk or operation list, publisher, or deletion grant. |
| Preparation | Build/canary VM/disk actions and direct serial readiness reads on their names, zonal operation GET and create dependencies; the named subnet and build/worker `actAs`; image create and global operation GET in the dedicated image project, conditioned image get/use and label writes. No published-image delete. |
| Cleanup | Dedicated project image list and global operation GET; conditioned image GET; conditioned DELETE only after both approvals. No worker inventory or image write other than the approved delete. |
| Attached guests | Signed identity only, with no project roles or broad Google API scopes. |

Project/collection operations that cannot safely be fenced by an existing
resource name still have project-level role bindings. This is why there are
dedicated projects, not why all API access must be project-wide. The CLI uses
exact-resource checks in addition to IAM. In particular, `instances.list`
authority exposes VM names and metadata in the worker project even if Pulse
filters its own results.

## Serving and inspection

`setup` and `upgrade` run under preparation ADC on a separate host with private
guest build networking. Use current guest binaries for both architectures.
Each architecture stages a fresh image, proves its native canary and contract,
then publishes with a fingerprint-checked label update. One architecture can
publish when the other fails. A failed build or unconfirmed insert may leave a
staged image; record the reported name/ID and investigate with authorized tools.
Never restore or insert an image under a previous name. Restoration is a new
bake/canary/publication under a fresh builder disk and fresh nonce.

`server` uses runtime ADC and an HTTPS endpoint for signed guest lease and
receipt. `images`, `launches`, `launches show LAUNCH_ID`, and `logs LAUNCH_ID`
query cloud state without opening the legacy store. Unfiltered worker listings
show the numeric VM ID and nonsecret launch key rather than reconstructing job
or launch IDs from a local ledger. `logs` reads fixed supervisor markers; it
does not return stdout/stderr bytes or establish workload completion. Missing,
late, expired or ambiguous records are not evidence of non-execution. Retention
is controlled by the Logging installation. Late entries that invalidate an
observation checkpoint require a fresh diagnostic read; there is no exact
cursor or terminal-event replay guarantee.

Submission has one request-scoped handoff opportunity. A signed receipt confirms
handoff, not successful execution; ambiguous creates or handoffs return
`unknown` without a transport replay or immediate fallback. The provider stops
cloud work before the reverse deadline to reserve reply time. If the reverse
reply itself is lost, the SDK reports uncertainty rather than recovering the
provider's per-launch results. Independent requests proceed even after restart.
If JobDB later makes a job eligible, normal Pulse polling can submit a new
launch ID; duplicate work is possible. There is no journal-backed worker cap
in cloud mode; use cloud quotas for hard limits. GCE's Spot delete policy,
run limit and auto-deleting boot disk bound workers; a late insert or orphan
disk can still need separate operator reconciliation. Never sweep by prefix.

The only post-dispatch source retry requires an attributable structured
rejection of the exact selected image, exact image/VM/disk absence, and a
strictly newer verified image in the same group. Generic 404s, other Compute
errors, and unknown operations or replies do not justify another insert. The
recognized source-specific form is exercised with fakes, not yet confirmed on
GCE. If the live race yields no attributable signal, it stays non-retriable.

## Log access gate

The Logging operator must review the source project's identity, provisioning
and retained inputs before granting access. Configure the existing serial view
with `source("projects/WORKER_PROJECT") AND resource.type = "gce_instance" AND log_id("serialconsole.googleapis.com/serial_port_1_output")`;
configure the preemption view with the same source and resource type but
`log_id("cloudaudit.googleapis.com/system_event")`. Do not route builder serial
output into that input. An unrelated VM in the same source with the same serial
log ID is visible through the view: instance-ID filters are **not** an IAM
boundary. Withhold `serial_source_review` if exclusivity or retained inputs
cannot be verified. Record the approved evidence reference in that plan field
only after the controls in the acceptance review (including both markers from
separate source projects routed to the same destination, and a same-source
negative fixture) pass. The bootstrap checks the view identity and filter and
then binds `roles/logging.viewAccessor` at the individual views.

Verify real preemption only with separate probe authorization: no more than
two sequential probes at ten minutes each and 45 minutes overall (or a shorter
approved limit). Require the actual GCE system event for the same project,
zone and numeric VM ID. Record the gap and reconcile at the deadline; simulated
interruption and missing logs are not proof.

## Deletion stays disabled until both gates pass

`clean` previews regardless of whether an approval file exists. Test actual
name-based deletion with the exact intended cleanup roles and conditions in
an isolated, separately authorized project. Verify witness and existing worker
survival, actual deletion, unrelated-name denial, and absence of extra
permissions. Use an authorized rehearsal administrator to stage the final
role and binding in that isolated environment; never give that principal
target write access as a substitute.

Separately, the target operator and IAM/identity administrators must account
for **all** effective `compute.images.create` principals in the actual image
project, not just the preparation ADC. Review the target project number,
reserved `pulse-i` namespace, project/folder/organization policy, expanded
roles/groups/conditions and all impersonation routes (token minting, keys,
federation and attached workloads). Cross-check organization-scope Policy
Analyzer with inherited policies and actual identity routes. Remove legacy
and temporary overlap; a partial inventory is not proof. Review CI, manual
publishing, import, lost-response handling, backups/recovery and restore paths
against one-use names. Unknown writers, incomplete visibility, or unreviewed
restore paths block enablement even if rehearsal passed.

Only after both separate reviews pass, put the approvals in the bootstrap plan
as `deletion_approval` and copy that object to a standalone JSON file for the
cleanup host:

```json
{
  "TargetProject": "pulse-images-example",
  "TargetProjectNumber": "123456789013",
  "Namespace": "pulse-i",
  "PublisherReview": "reference-to-approved-actual-target-writer-inventory",
  "RehearsalProject": "pulse-images-rehearsal",
  "RehearsalProjectNumber": "123456789014",
  "RehearsalReview": "reference-to-passed-final-role-deletion-rehearsal"
}
```

These references are operator attestations, not a substitute for the evidence
or an IAM policy analyzer. Keep the signed records in the operator's cutover
evidence. Bootstrap withholds the target delete binding without the approvals;
configure `image-project-number` to the reviewed target number before running
`clean --apply --deletion-approval APPROVAL.json`. Before changing any writer
policy, credential, or publishing/restore path, suspend cleanup on all hosts,
remove the binding if needed, and settle outstanding deletes before allowing
the change. Omission of the approvals on a rerun does not revoke existing
bindings. If the writer boundary cannot be proved, ask whether to move to a
fresh exclusively managed namespace and retest or defer destructive cleanup.

Cleanup rereads a candidate and its strictly newer same-group witness. It
checks identities and one-use provenance, deletes only by qualified name,
and does not replay an ambiguous DELETE. It never queries worker VMs or disks.
An unexpected ID stops destructive cleanup. GCE does not enforce the
newest-only rule for direct authorized deletes; immutable publishing names are
what make name-based deletion safe. An old numeric ID is not restorable after
deletion. Rebuilding a known-good revision gives it a new name and ID.
