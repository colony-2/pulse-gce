# Operator setup

Building the CLI, inspecting local state (`images`, `status`, `launches`,
`logs`), and running the offline tests do not require Google or collector
credentials. Native `setup`/`upgrade` creates paid GCE resources. Run it only
in a separately authorized project with quota, budget, private networking,
and a designated cleanup owner. IAM setup is also a separate operator action.

## Required configuration

Use flags or a private JSON config (`--config`, default
`~/.pulse/gce/provider.json`, owner-only permissions such as `0600`). JSON
uses the flag names without `--`. Paths in JSON are relative to that file;
paths on the command line are relative to the working directory. Store only
references, not credentials, in the config. See the [README](../README.md)
for how explicit flags, the file, and successfully activated settings interact.

| Setting or input | `setup` / `upgrade` | `server` | Where it comes from |
| --- | --- | --- | --- |
| `project`, `project-number`, `zone`, `subnet` | Required | Required; must match the prepared scope | Cloud operator: project ID, numeric project number (use a JSON string), zone supporting both fixed profiles, and private subnet resource path `projects/PROJECT/regions/REGION/subnetworks/SUBNET` |
| `guest-account` | Required for the canary | Required for workers | Unprivileged worker service account email, printed by the IAM helper |
| `build-account` | Required for the builder, distinct from `guest-account` | Not used | Unprivileged build VM service account email, printed by the helper |
| Application Default Credentials (ADC) | Required: preparation caller | Required: runtime caller | Separate host identities, **not** either guest service account. See below |
| `guest-cert`, `guest-key` | Required | Required | Operator-managed PEM certificate chain and matching private key. It must cover the active endpoint hostname; the guest must trust its chain |
| HTTPS origin and local bind address | Required: `prepare-endpoint`, `prepare-bind`, falling back independently to `guest-endpoint`, `guest-bind` | Required: `guest-endpoint`, `guest-bind` | Operator's private DNS/address, route, and listen address. The endpoint is a bare `https://host[:port]` origin; bind is `host:port` |
| `guest-arm64`, `guest-amd64`, Git and Go | Required | Not used | Trusted Linux supervisor binaries built from this release for both architectures, plus host Git and Go; see [build commands](../README.md#native-preparation-separate-approval-required) |
| `authorize-image-preparation` | Required as `--authorize-image-preparation` each time; never saved | Not used | Explicit operator authorization for native build VMs |
| `owner`, `collector` | Not used to contact a collector | Required | Operator's stable owner identifier and the collector operator's `host:port` |
| `reverse-auth` and collector credential references | Collector not contacted; configured references still must satisfy CLI validation | Required credentials for the chosen mode; default mode is `mtls` | Collector operator and the host secret store; see below |
| Verified active image pair | Created or reused; neither image activates alone | Needed to offer bases and accept work | Successful preparation under the same scope; inspect with `pulse-gce images --json` |

Both commands use the same private, durable state (`state-dir`, default
`~/.pulse/gce/state`). If set, `log-directory` moves the owner journal and
locks with the transcript; use the same overrides for preparation, serving
and local inspection. Restrict filesystem access and protect backups. If the
build and runtime processes share a host, select their credentials separately
and use different listener addresses for preparation and serving. The CLI
uses `guest-cert`/`guest-key` for both listeners; provide a chain valid for
both endpoints or override those references for the invocation that needs it.
A successful preparation saves effective settings, so use the intended server
references in the private config or pass explicit server overrides.

Optional preparation settings: `c2j-version` (`bundled` by default; also
`main`, `latest`, a version, or a commit), `timeout` (`2h`),
`bootstrap-timeout` (`45m`, also the maximum), and `progress` (`auto`).
Optional server settings include `name` (collector identity; defaults to
`owner`), `linux-capacity` (default `1`), `total-capacity` (additional cap),
plus reverse connection/RPC and poll settings. `log-max-age` defaults to
`72h`, `log-max-bytes` to 1 GiB, and `log-compress` to `true`. See the command
help for advanced flags. The supported transport is always outbound TLS.

## Credentials the operator supplies

- **Google API access:** Configure [ADC][adc] for the process. On Google
  Cloud, prefer an attached caller identity on the preparation or runtime
  host (with the `cloud-platform` scope on Compute Engine). Elsewhere, use
  [Workload Identity Federation][wif] or operator-approved short-lived
  impersonation. For example, `GOOGLE_APPLICATION_CREDENTIALS` can point
  to a protected federation configuration file rather than a service account
  key. For Go, `gcloud auth application-default login --impersonate-service-account=EMAIL`
  can set up local ADC when an administrator has already authorized the caller
  to impersonate that specific account. A plain `gcloud auth login` is not an
  ADC setup. Do not share the preparation ADC with `server`, or put ADC
  material in guest images, Pulse settings, or command arguments.
- **Collector reverse TLS:** In `mtls` mode, set both `tls-cert` and `tls-key`
  to protected PEM files for the identity registered with the collector. For
  `mutual-key`, set `reverse-auth` accordingly and provide exactly one of
  `shared-key-file` (preferred: a private regular file, e.g. `0600`) or
  `shared-key-env` (the **variable name**; inject its value from a secret store
  into the server service). Do not use a client cert/key in this mode. Do not
  paste the secret on the command line. For either mode, optionally set
  `tls-ca` to a PEM trust bundle (replaces system roots) and
  `tls-server-name` to the expected TLS hostname (defaults to the collector
  hostname). The collector operator must configure the matching identity and
  auth mode. The build process does not read the collector's secret values.
- **Private HTTPS:** Supply the private endpoint key as an owner-readable
  secret file and the matching chain as `guest-cert`. The worker and build
  base must trust the issuing CA; collector `tls-ca` only configures outbound
  collector trust, not guest trust. Allow private reachability from the subnet
  to the applicable endpoint and to JobDB. Builders also need allowlisted
  egress for the pinned build dependencies; the host needs the canonical c2j
  Git remote and access to Google Compute/auth and token verification keys.
- **Guest and job credentials:** GCE metadata issues the signed guest
  identity token; the attached account has no project roles. The collector
  submits the JobDB lease for the job. No operator-configured lease, lease
  file, or guest service account key is needed. The provider hands the lease
  to the matching guest once and the supervisor passes it to c2j on stdin.

## Provision identities and roles

[`scripts/setup-iam.sh`](../scripts/setup-iam.sh) previews its commands
without invoking `gcloud`. It targets an existing subnet in the same project.
Choose a dedicated worker project and an unused `--prefix` (default
`pulse-gce`). Use 5 to 20 characters: lowercase letters, digits, or hyphens;
start with a letter and end with a letter or digit. The longest account suffix,
`-worker-vm`, takes 10 of the 30 characters allowed in a service account ID.
Both preview and apply validate all generated account IDs before any `gcloud`
call. For example:

```bash
# Preview (no credentials or network access needed)
bash scripts/setup-iam.sh --project example-pulse --region us-central1 --subnet workers

# Only after review and project/IAM authorization; substitute actual values
bash scripts/setup-iam.sh --project example-pulse --region us-central1 --subnet workers --apply
```

Apply uses the active `gcloud` operator identity, which must be authorized to
create service accounts and custom roles and edit policy on the named project,
subnet and service accounts. It is separate from process ADC. Have the project
owner enable the IAM and Compute APIs and, for runtime preemption evidence,
the Cloud Logging API. Enable the IAM Credentials API if your ADC flow needs
impersonation. Existing project, network, firewall, DNS, quota, budget, API
enablement, and attached-host or federation configuration are operator inputs;
the helper does not create or change them. For Shared VPC, have its host
administrator configure the corresponding subnet-only access to the two
caller identities instead of applying this same-project helper unmodified.

The helper creates four service accounts and three custom roles:

| Identity | Granted access |
| --- | --- |
| Runtime ADC | Project-scoped worker instance and disk lifecycle, zonal operation reads, and prepared image use; Cloud Logging entry reads for system-event preemption evidence. No image creation/deletion or serial output access |
| Preparation ADC | Project-scoped builder/canary lifecycle, serial readiness checks, generation image creation/verification/cleanup, and zonal/global operation reads. No Cloud Logging entry reads |
| Both callers | `compute.subnetworks.use` on only the selected subnet; no external IP permission. Runtime can attach only the worker account; preparation can attach the builder account for bake and the worker account for canaries. `roles/iam.serviceAccountUser` is bound on those specific service accounts, not the project |
| Worker and build VM accounts | No project roles, no key creation; used as the distinct attached identities |

These are the grants made by the legacy same-project helper, not a minimum set
for GCE. [Cloud-backed mode](cloud-mode.md) scopes existing-resource actions,
separates images, and grants access to specific log views. In legacy mode,
the application checks resource ownership, but the project-level log grant is
not restricted to its query filter. The helper creates no key, credential file, secret, or
human/CI impersonation grant. An authorized operator must separately attach
the caller identities to their hosts or configure access through their chosen
ADC flow. Use the printed service account emails and subnet path as references,
not as credential material.

Apply is create-only, not an IAM migration tool. It stops on the first failing
command and may have applied earlier commands. On failure or a name collision,
inspect the printed command and current IAM state before manually completing
or undoing the reviewed changes; do not delete a pre-existing identity.

The helper is tested against mocked `gcloud`, not a live IAM policy. Before
production use, confirm the project's actual IAM/organization policy, native
boot on both architectures, private reachability, genuine Google guest
identity verification, and the target collector's deadline compatibility.

[adc]: https://cloud.google.com/docs/authentication/provide-credentials-adc
[wif]: https://cloud.google.com/iam/docs/workload-identity-federation
