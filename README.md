# pulse-gce

`pulse-gce` is an outbound Pulse baseline-3 provider for disposable GCE Spot
workers. The root Go package provides the admission, private guest control,
reconciliation, image preparation and log archive components. `cli.NewCommand`
constructs a fresh standalone command without starting a connection.

## Build and verify without GCP

Requires Linux, Git and Go 1.26. No Google credentials or project are needed for
these commands:

```sh
go build -o pulse-gce ./cmd/pulse-gce
./pulse-gce images --json                 # {"images":[]} until a pair is verified and activated
bash scripts/verify.sh
```

`verify.sh` also needs curl, jq, ripgrep, tar and sha256sum. It verifies the digest and
source revision of the pinned Floci image, runs the native emulator executable
in Compute mock mode and contacts its REST API only on loopback. It neither
needs a Docker daemon nor runs guest code in the emulator. The test adapter
substitutes fixture machine/disk and image identifiers only after checking the
untouched worker request. The script fetches dependencies and the emulator image
if not cached; for an extracted, digest-matched Linux AMD64 emulator executable,
set `PULSE_GCE_FLOCI_NATIVE` to use it without fetching the image. The C2 verify
hook runs this script against the candidate. There is no publication hook in this
repository.

## Configuration and operation

See the [operator setup guide](docs/operator-setup.md) for required settings,
credential sources, and the preview-first [IAM setup script](scripts/setup-iam.sh).
For deployments using a dedicated image project, see the [cloud mode runbook](docs/cloud-mode.md).
Set `image-project` to opt in. The commands below describe legacy mode unless noted otherwise.

Use `pulse-gce --help` and `pulse-gce <command> --help` for the command contract.
Root settings can be supplied before or after the command. Explicit flags beat
saved settings, including explicit zero, `false` and `bundled`. A selected
`--config` is a private JSON object of settings (default
`~/.pulse/gce/provider.json`). Paths supplied there are relative to that file;
CLI paths are relative to the working directory. `setup` and `upgrade` commit
canonical effective settings and both verified image IDs in one transaction in
the private owner journal. An unchanged configuration file does not override
those committed settings; editing that file supplies new settings on the next
invocation. Put nondefault state and archive paths in the configuration file or
pass them on every invocation. The `--log-directory` override locates the owner
journal and locks with the transcript, on the same durable private volume.

For `server`, set `--owner`, `--collector host:port`, GCE project, project number,
zone, subnet and the dedicated unprivileged worker service account. Supply
`--guest-endpoint`, `--guest-bind`, `--guest-cert`, and `--guest-key` for a separate
private HTTPS service reachable by the workers. Use trusted TLS roots on the
guest base and a certificate with the endpoint hostname. Restrict guest ingress
and egress at the VPC boundary; workers get no public IP. Use fixed private
endpoint addresses for the lifetime of a launch. The worker supervisor blocks
unprivileged access to metadata and the control endpoint. Neither network
reachability nor guest firewall behavior is proven by the emulator.

The collector uses TLS 1.3. Configure a client cert/key for `mtls` (default), or
one private shared-key file or environment reference for `mutual-key`. An
optional `--tls-ca` replaces the system trust roots; `--tls-server-name` defaults
to the collector hostname. Legacy `--outbound`, `--ca`, `--cert`, `--key`, and
`--server-name` are aliases. Differing values within one settings tier fail.
The legacy `--reconnect-attempts` setting never limits reconnects and is not
saved. TLS protocol or authentication failures are not transient reconnects.

Launches use only `ubuntu-26.04-arm64` on `n4a-highcpu-2` and
`ubuntu-26.04-amd64` on `n4d-highcpu-2`, via Spot with private gVNIC and an
auto-delete 30 GiB Hyperdisk Balanced boot disk. A requested strict start window
or positive infrastructure timeout is unsupported. Omit both from dispatches to
this provider; the independent provisioning deadline, GCE deletion timer and
guest watchdog are not a substitute for either allocation constraint. A lost or
ambiguous insert never causes a second insert. Unresolved cleanup continues to
consume capacity and needs an operator if ownership or absence cannot be proven.

`launches show` separates observed process exit, infrastructure cause, cleanup
and archive health. `logs ID` reads the same committed stream as a Pulse submit
listener. Use `--follow` to wait, `--json` for binary-safe composite records, or
`--stream=all|stdout|stderr` for raw output. Offsets count worker bytes before
stream filtering. Logs are kept for 72 hours after completion and finalization
unless older completed records are evicted under the default 1 GiB logical byte
budget. An explicit evicted offset fails rather than restarting. Inspect the
private journal from a stable host and back it up under your data handling rules.

## Native preparation: separate approval required

Do not run `setup` or `upgrade` against GCE without a separately authorized
project, quota, budget, service identities and cleanup owner. Both commands
require `--authorize-image-preparation`; this flag is deliberately not saved.
Use dedicated image-build ADC for those commands and runtime-only ADC for
`server`, distinct from the service accounts attached to builder/worker VMs.
Build the trusted supervisor for each architecture from the same release:

```sh
for arch in arm64 amd64; do
  CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -o "pulse-gce-guest-$arch" ./cmd/pulse-gce-guest
done
```

Supply the resulting files as `--guest-arm64` and `--guest-amd64`. Supply a
separate `--build-account` and use `--prepare-bind` and `--prepare-endpoint` to
keep the builder endpoint separate from a running provider. The guest TLS
certificate must cover the preparation hostname too. Builders need access to
locked Nix artifacts and the private preparation endpoint. Canary and worker
boot do not run package installation. Once prepared, `server` runs without Git,
Go or any package-manager calls by the provider.

`--c2j-version=main` resolves `refs/heads/main` once for both builds; `latest`
selects the highest stable c2j tag, and `bundled` uses the checked-in commit pin.
Each candidate boots on its exact profile before activation. A failed build or
canary preserves the previous generation and saved selector. `images --json`
shows ready entries under `images` and, when present, the scoped `last_failure`
with a sanitized stage, reason, and known candidate details. Raw errors and
selectors are not stored in the failure report. The next authorized maintenance
run reconciles the previous run's unpublished resources. Save exact job and cleanup
observations with the designated operator. Never remove a resource just because
its name resembles a Pulse resource.

Native ARM64/AMD64 boot and measurement, network and metadata isolation, signed
Google identity end to end, and target Pulse collector deadline compatibility
still require an authorized deployment check.
