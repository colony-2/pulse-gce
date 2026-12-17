# Pulse GCE

Pulse's reverse provider for disposable Google Compute Engine Spot workers. It offers the fixed `ubuntu-26.04-arm64` and `ubuntu-26.04-amd64` profiles. The provider and workers stay in an existing worker project and private subnet; a separate image project holds their prepared images. There is no local journal or migration path.

1. An authorized operator previews and applies [bootstrap](docs/operator-setup.md#bootstrap-once).
2. With the generated configuration and scoped preparation ADC, run `pulse-gce setup --c2j-version main`. The Linux caller can run inside or outside Google Cloud; it needs outbound access, not a listener, certificates or a running Pulse service.
3. Independently configure `pulse-gce server` using runtime ADC, the worker HTTPS handoff endpoint, collector settings and a restricted Cloud Logging view. See the [operator guide](docs/operator-setup.md#serve-and-inspect-separately).

`setup` reuses a matching image only if it is the one currently selected for its architecture. `pulse-gce upgrade --c2j-version main` always prepares and verifies fresh images. `main` resolves once to an immutable commit for both profiles. Future admissions discover the newest compatible verified image; accepted workers keep their original image. Verification and publication are per architecture. Serial and preemption diagnostics use restricted Cloud Logging views; no job transcript is stored locally.

The supported versioned Linux Nix install includes the native CLI, both guest executables, Git with HTTPS support, and Go 1.26. Standalone archives are also available for manual installations with their own tools; build them with `bash scripts/package-linux.sh VERSION amd64 OUTPUT_DIRECTORY` or substitute `arm64`.

Run offline verification with `bash scripts/verify.sh`. The suite does not authorize or perform cloud changes or live qualification.
