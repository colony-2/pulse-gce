# Pulse GCE operator setup

## Bootstrap once

Use a reviewed plan with the ID of a **new** image project and an existing worker project, its numeric project number, and a subnet in the selected zone's region. Confirm the billing account, parent, organization image policy, worker quota and API reachability first. Select a zone that supports both fixed machine profiles. The existing network owner must supply the routes, firewall and outbound access; bootstrap does not modify them.

```json
{
  "image_project": "pulse-images-example",
  "image_parent": "folder/123456789",
  "image_billing": "AAAAAA-BBBBBB-CCCCCC",
  "worker_project": "pulse-workers-example",
  "worker_project_number": "123456789012",
  "zone": "us-central1-a",
  "subnet": "pulse-private",
  "owner": "pulse-example",
  "account_prefix": "pulse-example",
  "preparation_principals": ["user:operator@example.org"],
  "runtime_attach_principals": []
}
```

`preparation_principals` can also contain approved, narrowly selected Workload Identity Federation `principal://` or `principalSet://` members. Bootstrap does not create or change an identity pool. An empty list makes no impersonation grants. The optional `runtime_attach_principals` only permits approved principals to attach the runtime identity; it does not change any host.

Run `bash scripts/bootstrap-cloud.sh plan.json` for an offline preview. After separate approval, `bash scripts/bootstrap-cloud.sh plan.json --apply` creates the image project, links billing, enables the required APIs and creates the keyless preparation, runtime, bake, canary and worker accounts. It scopes the build input bucket grant to preparation only. It does not create logging views, route or firewall rules, certificates, service-account keys, a collector enrollment, or any hosts. Neither preparation nor runtime receives image-deletion permission.

Preserve `plan.json.pulse-state.json` beside the unchanged plan. If an operation or reply is interrupted, rerun with the same plan and state. Bootstrap reads existing ownership markers and numeric IDs before resuming; do not delete the state to bypass a mismatch. An existing project or bucket is never adopted by name. Reapply to a complete environment performs no cloud mutations. Protect the generated `plan.json.preparation.json` with mode `0600`.

## Prepare from Linux

On Linux AMD64 or ARM64 with Nix installed, install `github:colony-2/pulse-gce/RELEASE_REF#pulse-gce` with `nix profile install`, substituting the actual release tag or commit. This includes both guest executables and the pinned Go 1.26 and Git tools; preparation uses the installed tools rather than `PATH`, with host CA trust. For a manual installation, unpack the matching standalone archive, retain its `libexec/pulse-gce` layout and supply Git with HTTPS support and Go 1.26 on `PATH`.

Install the generated prep configuration as `~/.pulse/gce/preparation.json`, or pass `--config` explicitly. Settings files use flag names without `--`; paths in a file are relative to that file. Only nonsecret preparation settings are saved to the default prep path after success. The separate serving config is not read or overwritten.

On a workstation, use `gcloud auth application-default login --impersonate-service-account=PREPARATION_ACCOUNT`. For off-cloud automation, point `GOOGLE_APPLICATION_CREDENTIALS` at the approved federated credential configuration that impersonates the same preparation account. Inside GCE, attach the preparation identity to an operator-chosen caller with the required Cloud Platform scope; no host is provisioned by bootstrap. Do not create service-account keys. The caller needs outbound connectivity to Git/build dependencies and approved Google auth, Compute, Storage and verification APIs. The ephemeral guests use the supplied subnet and need their own private reachability to metadata and the APIs and package sources used during preparation.

```sh
pulse-gce setup --c2j-version main
pulse-gce upgrade --c2j-version main
```

These commands can create billable GCE resources. Run under the approved quota and budget; there is no extra confirmation prompt. `setup` compares the selected image for each architecture to the pinned inputs, and builds if only an older image matches. Explicit `upgrade` always builds. Serialize preparation commands for an environment. Only the two executable inputs are uploaded to private Cloud Storage. The bake guest receives a short-lived, object-scoped credential sealed to its ephemeral key and downloads the pinned generations. Compute creates the candidate from the bake VM's disk, and the CLI reads a native canary's signed, sealed proof through Compute serial output. Failed verification does not label a candidate as eligible. If publication is unconfirmed, inspect the reported exact image ID before another run. Image failures are per architecture; previously verified images remain available. Only a separately authorized cleanup identity may remove eligible images using `clean` and its independent deletion approvals.

## Serve and inspect separately

Deploy `pulse-gce server` separately with the runtime account, worker scope, `owner`, and `image-project` matching preparation. Give it the existing worker-reachable HTTPS `guest-endpoint` and local `guest-bind`, and supply the matching `guest-cert` and `guest-key`. Configure the `collector`, trust, and either mTLS client credentials or the mutual-key reference. Default serving config is `~/.pulse/gce/provider.json`; its optional `runtime-dir` is an SDK base directory, not a journal. Bootstrap and preparation do not read certificates or connect to the collector.

Work with the Logging owner to provide a restricted `serial-view` and, if needed, a separate `preemption-view`. Use full `projects/PROJECT/locations/LOCATION/buckets/BUCKET/views/VIEW` names and bind the runtime principal only to reviewed views that exclude unrelated logs at the source. Provider-side filtering is not a substitute for IAM isolation. Never grant project-wide log access as a workaround; do not go live if isolation cannot be demonstrated.

`images` lists selected verified bases. `status`, `launches` and `logs` look up cloud inventory or diagnostics, not a local job journal. Before first live use, obtain separate authorization for a disposable environment and check both native architectures, exact image and disk identity, account scopes, signed proof, IAM denials and post-upgrade admission. An offline test run does not establish that the organization's IAM, network, quota or log isolation works in production.
