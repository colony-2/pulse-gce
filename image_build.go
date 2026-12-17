package pulsegce

import (
	"context"
	"crypto/ecdh"
	"crypto/sha256"
	"debug/elf"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const nixpkgsRevision = "39ad350a0602fa0a58a544344e3e9187526ea45c"
const nixVersion = "2.30.2"
const readinessPrefix = "PULSE_GCE_CANARY_V2"

//go:embed bake_input.js
var bakeInputScript string

var nixSHA256 = map[string]string{
	"amd64": "a53ceb24793488510f67baaed59dc7c049af6d3c7683cd7760274f7a1bec7b2a",
	"arm64": "b9c5d93dfce77ac2c9727bcdd8791fc8f2529f56b22f71f0644671929ac03fe2",
}
var lockedPackages = []string{"bash", "coreutils", "cacert", "git", "curl", "jq", "gnutar", "gzip", "xz", "unzip", "openssh", "go_1_26", "nodejs_24", "pnpm", "python3", "uv", "iptables"}

const guestService = `[Unit]
Description=Pulse GCE attempt supervisor
Wants=network-online.target
After=network-online.target nix-daemon.socket
[Service]
Type=exec
ExecStart=/opt/pulse-gce/bin/supervise
Restart=no
KillMode=control-group
TimeoutStopSec=35s
LimitCORE=0
NoNewPrivileges=true
[Install]
WantedBy=multi-user.target
`
const dispatchGuest = `#!/bin/bash
set -euo pipefail
phase=$(/opt/pulse-gce/tools/bin/curl --noproxy '*' --max-time 5 -fsS -H 'Metadata-Flavor: Google' http://169.254.169.254/computeMetadata/v1/instance/attributes/pulse-phase || true)
case "$phase" in
  canary) exec /opt/pulse-gce/bin/guest canary ;;
  bake) exit 0 ;;
  '') exec /opt/pulse-gce/bin/guest ;;
  *) exit 1 ;;
esac
`

type NativeBuildConfig struct {
	Scope               Scope
	BuildAccount        string
	CanaryAccount       string
	BuildBucket         string
	GitTool, GoTool     string
	GuestBinaries       map[string]string
	PerGuestLimit       time.Duration
	ImageProject, Owner string
}

type NativeBuilder struct {
	compute     *RESTCompute
	config      NativeBuildConfig
	identity    IdentityVerifier
	temp        string
	guestDigest map[string]string
	lockDigest  string
	checkout    string
	commit      string
}

type artifact struct{ path, digest string }

func NewNativeBuilder(ctx context.Context, config NativeBuildConfig, compute *RESTCompute) (*NativeBuilder, error) {
	if !validInspectionScope(config.Scope, config.Owner) || config.Scope.Subnet == "" || !bucketName.MatchString(config.BuildBucket) || !resourceName.MatchString(config.ImageProject) || config.ImageProject == config.Scope.Project || config.PerGuestLimit <= 0 || config.PerGuestLimit > 45*time.Minute {
		return nil, errors.New("invalid bootstrap preparation scope, image project, or build bucket")
	}
	if config.GitTool == "" {
		config.GitTool = "git"
	}
	if config.GoTool == "" {
		config.GoTool = "go"
	}
	accounts := map[string]bool{}
	for _, account := range []string{config.BuildAccount, config.CanaryAccount, config.Scope.GuestAccount} {
		if !strings.HasSuffix(account, "@"+config.Scope.Project+".iam.gserviceaccount.com") || accounts[account] {
			return nil, errors.New("bootstrap requires separate builder, canary and worker accounts in the worker project")
		}
		accounts[account] = true
	}
	tmp, err := os.MkdirTemp("", "pulse-gce-build-")
	if err != nil {
		return nil, err
	}
	builder := &NativeBuilder{compute: compute, config: config, temp: tmp, guestDigest: map[string]string{}, identity: GoogleIdentity{requireFresh: true}}
	success := false
	defer func() {
		if !success {
			_ = builder.Close()
		}
	}()
	lock := sha256.New()
	fmt.Fprintf(lock, "%s\n%s\n%s\n%s\n%s\n%s\n%s", nixpkgsRevision, nixVersion, strings.Join(lockedPackages, ","), guestService, dispatchGuest, bakeTemplate, bakeInputScript)
	compiler, err := buildCommand(ctx, tmp, []string{"GOTOOLCHAIN=local", "GOENV=off"}, config.GoTool, "env", "GOVERSION")
	if err != nil {
		return nil, err
	}
	fmt.Fprintf(lock, "\ncompiler %s", compiler)
	for _, profile := range Profiles() {
		if !digestPattern.MatchString(nixSHA256[profile.Arch]) {
			return nil, errors.New("invalid Nix artifact digest")
		}
		path := config.GuestBinaries[profile.Arch]
		if err := verifyELF(path, profile.Arch); err != nil {
			return nil, fmt.Errorf("invalid trusted supervisor for %s: %w", profile.Arch, err)
		}
		staged := filepath.Join(tmp, "supervisor-"+profile.Arch)
		artifact, err := stageArtifact(path, staged)
		if err != nil {
			return nil, err
		}
		builder.guestDigest[profile.Arch] = artifact.digest
		fmt.Fprintf(lock, "\n%s %s %s", profile.Arch, artifact.digest, nixSHA256[profile.Arch])
	}
	builder.lockDigest = hex.EncodeToString(lock.Sum(nil))
	if builder.compute == nil {
		builder.compute, err = NewADCCompute(ctx)
		if err != nil {
			return nil, err
		}
	}
	success = true
	return builder, nil
}

func (builder *NativeBuilder) LockDigest() string { return builder.lockDigest }
func (builder *NativeBuilder) Close() error {
	if builder.temp != "" {
		return os.RemoveAll(builder.temp)
	}
	return nil
}

func verifyELF(path, arch string) error {
	file, err := elf.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	machines := map[string]elf.Machine{"arm64": elf.EM_AARCH64, "amd64": elf.EM_X86_64}
	if file.Machine != machines[arch] || file.Class != elf.ELFCLASS64 {
		return errors.New("wrong supervisor architecture")
	}
	for _, program := range file.Progs {
		if program.Type == elf.PT_INTERP {
			return errors.New("supervisor must be statically linked")
		}
	}
	return nil
}

func stageArtifact(source, target string) (artifact, error) {
	input, err := os.Open(source)
	if err != nil {
		return artifact{}, err
	}
	defer input.Close()
	output, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return artifact{}, err
	}
	hash := sha256.New()
	_, copyErr := io.Copy(io.MultiWriter(output, hash), input)
	closeErr := output.Close()
	if err := errors.Join(copyErr, closeErr); err != nil {
		return artifact{}, err
	}
	return artifact{path: target, digest: hex.EncodeToString(hash.Sum(nil))}, nil
}

func buildCommand(ctx context.Context, directory string, env []string, name string, args ...string) (string, error) {
	command := exec.CommandContext(ctx, name, args...)
	command.Dir = directory
	command.Env = append(command.Environ(), env...)
	output, err := command.Output()
	if err != nil {
		return "", fmt.Errorf("%s %s failed: %w", name, args[0], err)
	}
	return strings.TrimSpace(string(output)), nil
}

func (builder *NativeBuilder) buildC2J(ctx context.Context, input BuildInput) (artifact, error) {
	if builder.checkout == "" {
		directory := filepath.Join(builder.temp, "c2j-source")
		if err := os.Mkdir(directory, 0700); err != nil {
			return artifact{}, err
		}
		for _, args := range [][]string{{"init", "--quiet"}, {"fetch", "--quiet", "--depth=1", C2JRemote, input.Commit}, {"checkout", "--quiet", "--detach", "FETCH_HEAD"}} {
			if _, err := buildCommand(ctx, directory, nil, builder.config.GitTool, args...); err != nil {
				return artifact{}, err
			}
		}
		actual, err := buildCommand(ctx, directory, nil, builder.config.GitTool, "rev-parse", "HEAD")
		if err != nil || actual != input.Commit {
			return artifact{}, errors.New("fetched c2j commit does not match exact request")
		}
		builder.checkout = directory
		builder.commit = actual
	}
	if builder.commit != input.Commit {
		return artifact{}, errors.New("refusing to mix c2j commits across architectures")
	}
	binary := filepath.Join(builder.temp, "c2j-"+input.Profile.Arch)
	if _, err := buildCommand(ctx, builder.checkout, []string{"GOOS=linux", "GOARCH=" + input.Profile.Arch, "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=", "GOENV=off", "GOTOOLCHAIN=local", "GOAMD64=v1", "GOARM64=v8.0", "PATH=" + filepath.Dir(builder.config.GitTool) + string(os.PathListSeparator) + os.Getenv("PATH")}, builder.config.GoTool, "build", "-mod=readonly", "-trimpath", "-buildvcs=true", "-o", binary, "./cmd/c2j"); err != nil {
		return artifact{}, err
	}
	provenance, err := buildCommand(ctx, builder.checkout, []string{"GOENV=off", "GOTOOLCHAIN=local"}, builder.config.GoTool, "version", "-m", binary)
	if err != nil || !strings.Contains(provenance, "\tvcs.revision="+input.Commit+"\n") || !strings.Contains(provenance, "\tvcs.modified=false") {
		return artifact{}, errors.New("c2j binary not built from immutable selected source")
	}
	if err := verifyELF(binary, input.Profile.Arch); err != nil {
		return artifact{}, err
	}
	return stageArtifact(binary, binary+"-serve")
}

type restImage struct {
	ID, Name, Architecture, Status                              string
	SourceDiskID, CreationTimestamp, SelfLink, LabelFingerprint string
	Deprecated                                                  *struct{ State string }
	Labels                                                      map[string]string
}

func archMatches(arch, actual string) bool {
	return arch == "arm64" && actual == "ARM64" || arch == "amd64" && actual == "X86_64"
}

func (builder *NativeBuilder) ResolveUbuntu(ctx context.Context, profile Profile) (ImageRef, error) {
	var image restImage
	if err := builder.compute.request(ctx, http.MethodGet, builder.compute.endpoint+global("ubuntu-os-cloud", "images/family", profile.Family), nil, &image); err != nil {
		return ImageRef{}, err
	}
	ref := ImageRef{Project: "ubuntu-os-cloud", Name: image.Name, ID: image.ID}
	if !ref.valid() || image.Status != "READY" || !archMatches(profile.Arch, image.Architecture) {
		return ImageRef{}, errors.New("Ubuntu 26.04 source is not ready for requested architecture")
	}
	return ref, nil
}

type preparationResource struct {
	Key, Challenge, Name, InstanceID, DiskID, SourceID, ImageID string
	Kind                                                        string
	Scope                                                       Scope
}

func (builder *NativeBuilder) await(ctx context.Context, scope Scope, operation Operation, globalOperation bool) (Operation, error) {
	if operation.Name == "" {
		return operation, errors.New("cloud mutation acceptance uncertain")
	}
	for !operation.Done {
		if !wait(ctx, time.Second) {
			return operation, ctx.Err()
		}
		var err error
		if globalOperation {
			var wire restOperation
			err = builder.compute.request(ctx, http.MethodGet, builder.compute.endpoint+global(scope.Project, "operations", operation.Name), nil, &wire)
			operation = wire.operation()
		} else {
			operation, err = builder.compute.Operation(ctx, scope, operation.Name)
		}
		if err != nil {
			return operation, err
		}
	}
	if operation.Failed {
		return operation, errors.New("Compute operation failed")
	}
	return operation, nil
}

func (builder *NativeBuilder) makeVM(ctx context.Context, input BuildInput, source ImageRef, phase string, body func(string) []metadataItem) (preparationResource, error) {
	request, challenge, err := randomFence()
	if err != nil {
		return preparationResource{}, err
	}
	resource := preparationResource{Key: request, Kind: phase, Name: "pulse-" + phase + "-" + challenge[:20], Challenge: challenge, SourceID: source.ID, Scope: builder.config.Scope}
	if phase == "bake" {
		resource.Scope.GuestAccount = builder.config.BuildAccount
	} else {
		resource.Scope.GuestAccount = builder.config.CanaryAccount
	}
	timer := builder.config.PerGuestLimit + 3*time.Minute
	req := instanceRequest(resource.Name, input.Profile, resource.Scope, source, phase != "bake", resource.Challenge, timer, append(body(challenge), metadataItem{"serial-port-enable", "FALSE"}))
	operation, err := builder.compute.insert(ctx, resource.Scope, request, req)
	if err != nil {
		return resource, err
	}
	operation, err = builder.await(ctx, resource.Scope, operation, false)
	confirmed := operation.Done && matchesCloudOperation(operation, Attempt{Scope: resource.Scope, VM: resource.Name, RequestID: request})
	if confirmed && numericID.MatchString(operation.TargetID) {
		resource.InstanceID = operation.TargetID
	}
	if err != nil {
		return resource, err
	}
	if !confirmed {
		return resource, errors.New("preparation create operation identity not confirmed")
	}
	if !numericID.MatchString(resource.InstanceID) {
		return resource, errors.New("preparation VM identity not observed")
	}
	disk, err := builder.compute.Disk(ctx, resource.Scope, resource.Name)
	if err != nil || disk.Challenge != resource.Challenge || disk.SourceImageID != source.ID || !numericID.MatchString(disk.ID) {
		return resource, errors.New("cannot validate preparation boot disk provenance")
	}
	resource.DiskID = disk.ID
	return resource, nil
}

func (builder *NativeBuilder) cleanupVM(ctx context.Context, resource preparationResource, retainDisk bool) error {
	if resource.Name == "" {
		return nil
	}
	issue := func() error {
		return fmt.Errorf("preparation resources unresolved for %s; verify exact resources with authorized controls", resource.Name)
	}
	if !numericID.MatchString(resource.InstanceID) || !numericID.MatchString(resource.DiskID) {
		return issue()
	}
	for {
		machine, err := builder.compute.Instance(ctx, resource.Scope, resource.Name)
		if errors.Is(err, ErrResourceNotFound) {
			break
		}
		if err != nil || machine.Challenge != resource.Challenge || !numericID.MatchString(machine.ID) || resource.InstanceID != "" && resource.InstanceID != machine.ID {
			return issue()
		}
		disk, err := builder.compute.Disk(ctx, resource.Scope, resource.Name)
		if err != nil || disk.Challenge != resource.Challenge || disk.ID != resource.DiskID || disk.SourceImageID != resource.SourceID || machine.OtherAutoDelete || machine.BootDisk != resource.Name {
			return issue()
		}
		if err := ignoreMissing(builder.compute.DeleteInstance(ctx, resource.Scope, resource.Name)); err != nil {
			return issue()
		}
		if !wait(ctx, time.Second) {
			return issue()
		}
	}
	for {
		disk, err := builder.compute.Disk(ctx, resource.Scope, resource.Name)
		if errors.Is(err, ErrResourceNotFound) {
			if retainDisk || resource.InstanceID == "" && resource.DiskID == "" {
				return issue()
			}
			return nil
		}
		if err != nil || disk.Challenge != resource.Challenge || disk.SourceImageID != resource.SourceID || !numericID.MatchString(disk.ID) || resource.DiskID != "" && disk.ID != resource.DiskID {
			return issue()
		}
		if retainDisk {
			return nil
		}
		if !wait(ctx, time.Second) {
			return issue()
		}
		if err := ignoreMissing(builder.compute.DeleteDisk(ctx, resource.Scope, resource.Name)); err != nil {
			return issue()
		}
	}
}

func (builder *NativeBuilder) checkBuildVM(ctx context.Context, vm preparationResource) (restMachine, error) {
	wire, err := builder.compute.getMachine(ctx, vm.Scope, vm.Name)
	machine := builder.compute.machine(wire, vm.Scope, vm.Name)
	if err != nil || machine.ID != vm.InstanceID || machine.Challenge != vm.Challenge || machine.BootDisk != vm.Name || machine.OtherAutoDelete ||
		len(wire.ServiceAccounts) != 1 || wire.ServiceAccounts[0].Email != vm.Scope.GuestAccount || len(wire.ServiceAccounts[0].Scopes) != 0 {
		return wire, errors.New("preparation instance, account or boot disk unconfirmed")
	}
	disk, err := builder.compute.Disk(ctx, vm.Scope, vm.Name)
	if err != nil || disk.ID != vm.DiskID || disk.SourceImageID != vm.SourceID || disk.Challenge != vm.Challenge {
		return wire, errors.New("preparation disk identity or source unconfirmed")
	}
	return wire, nil
}

func (builder *NativeBuilder) serialLine(ctx context.Context, vm preparationResource, prefix string) (string, error) {
	var offset string
	pending := ""
	for {
		if _, err := builder.checkBuildVM(ctx, vm); err != nil {
			return "", err
		}
		var output struct{ Contents, Next string }
		target := builder.compute.endpoint + zonal(vm.Scope, "instances", vm.Name) + "/serialPort?port=1"
		if offset != "" {
			target += "&start=" + url.QueryEscape(offset)
		}
		if err := builder.compute.request(ctx, http.MethodGet, target, nil, &output); err != nil {
			return "", err
		}
		if len(pending)+len(output.Contents) > 2<<20 {
			return "", errors.New("oversized preparation serial response")
		}
		pending += output.Contents
		var result string
		for {
			line, remainder, ok := strings.Cut(pending, "\n")
			if !ok {
				break
			}
			pending = remainder
			if strings.HasPrefix(line, prefix) {
				if result != "" || len(line) > maxPrepareRecord+len(prefix)+64 {
					return "", errors.New("duplicate or oversized preparation serial record")
				}
				result = strings.TrimSpace(strings.TrimPrefix(line, prefix))
				if result == "" {
					return "", errors.New("empty preparation serial record")
				}
			}
		}
		if result != "" {
			if _, err := builder.checkBuildVM(ctx, vm); err != nil {
				return "", err
			}
			return result, nil
		}
		offset = output.Next
		if !wait(ctx, 2*time.Second) {
			return "", ctx.Err()
		}
	}
}

func (builder *NativeBuilder) stop(ctx context.Context, resource preparationResource) error {
	if _, err := builder.checkBuildVM(ctx, resource); err != nil {
		return err
	}
	var result restOperation
	if err := builder.compute.request(ctx, http.MethodPost, builder.compute.endpoint+zonal(resource.Scope, "instances", resource.Name)+"/stop", nil, &result); err != nil {
		return err
	}
	_, err := builder.await(ctx, resource.Scope, result.operation(), false)
	return err
}

func (builder *NativeBuilder) bake(ctx context.Context, input BuildInput, binary artifact) (vm preparationResource, err error) {
	asset := artifact{filepath.Join(builder.temp, "supervisor-"+input.Profile.Arch), builder.guestDigest[input.Profile.Arch]}
	_, attempt, err := randomFence()
	if err != nil {
		return vm, err
	}
	var objects []buildObject
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		err = errors.Join(err, builder.removeObjects(cleanup, objects...))
	}()
	for index, artifact := range []artifact{binary, asset} {
		name := "pulse-build/" + attempt + "/" + []string{"c2j", "guest"}[index]
		object, err := builder.stageObject(ctx, name, artifact)
		if err != nil {
			return vm, fmt.Errorf("stage %s: %w", name, err)
		}
		objects = append(objects, object)
	}
	key, err := prepareKey()
	if err != nil {
		return vm, err
	}
	manifestJSON, _ := json.Marshal([]any{builder.config.BuildBucket, objects})
	manifest := fmt.Sprintf("%x", sha256.Sum256(manifestJSON))
	public := preparePublic(key)
	guestCtx, cancel := context.WithTimeout(ctx, builder.config.PerGuestLimit)
	defer cancel()
	vm, err = builder.makeVM(guestCtx, input, input.Ubuntu, "bake", func(challenge string) []metadataItem {
		args, _ := json.Marshal([]any{challenge, public, manifest, builder.config.BuildBucket, objects})
		return []metadataItem{{"pulse-phase", "bake"}, {"pulse-prepare-key", public}, {"startup-script", bakeScript(input.Profile.Arch, string(args), binary.digest, asset.digest, challenge)}}
	})
	if err != nil {
		return vm, err
	}
	announcement, err := builder.serialLine(guestCtx, vm, "PULSE_GCE_BAKE_KEY_V1 "+vm.Challenge+" ")
	if err != nil {
		return vm, err
	}
	nonce, guestKey, found := strings.Cut(announcement, " ")
	if !found || !digestPattern.MatchString(nonce+nonce) || len(guestKey) != 43 {
		return vm, errors.New("malformed bake key announcement")
	}
	token, err := builder.bakeToken(guestCtx, objects...)
	if err != nil {
		return vm, err
	}
	payload, _ := json.Marshal(struct {
		Token   string
		Expires int64
	}{token.AccessToken, token.Expiry.Unix()})
	record, err := sealPreparation(key, guestKey, "bake:"+vm.Challenge+":"+vm.InstanceID+":"+nonce+":"+manifest, payload)
	clear(payload)
	if err != nil {
		return vm, errors.New("cannot seal build input credential")
	}
	if err := builder.sendBakeInput(guestCtx, vm, public, record); err != nil {
		return vm, err
	}
	ready, err := builder.serialLine(guestCtx, vm, "PULSE_GCE_BAKE_V1 "+vm.Challenge+" "+binary.digest+" ")
	if err != nil {
		return vm, err
	}
	if ready != "ready" {
		return vm, errors.New("malformed bake readiness record")
	}
	return vm, builder.stop(guestCtx, vm)
}

func (builder *NativeBuilder) sendBakeInput(ctx context.Context, vm preparationResource, public, record string) error {
	current, err := builder.checkBuildVM(ctx, vm)
	if err != nil || current.Metadata.Fingerprint == "" {
		return errors.New("cannot confirm bake metadata identity")
	}
	values := map[string]string{}
	for _, item := range current.Metadata.Items {
		if _, exists := values[item.Key]; exists || item.Key == "pulse-bake-input" {
			return errors.New("unexpected bake metadata state")
		}
		values[item.Key] = item.Value
	}
	if values["pulse-phase"] != "bake" || values["serial-port-enable"] != "FALSE" || values["pulse-prepare-key"] != public {
		return errors.New("bake metadata no longer matches launch")
	}
	items := append(current.Metadata.Items, metadataItem{"pulse-bake-input", record})
	var wire restOperation
	if err := builder.compute.request(ctx, http.MethodPost, builder.compute.endpoint+zonal(vm.Scope, "instances", vm.Name)+"/setMetadata",
		map[string]any{"fingerprint": current.Metadata.Fingerprint, "items": items}, &wire); err != nil {
		return err
	}
	op, err := builder.await(ctx, vm.Scope, wire.operation(), false)
	if err != nil || op.TargetID != vm.InstanceID || !matchesCloudOperation(op, Attempt{Scope: vm.Scope, VM: vm.Name}) {
		return errors.New("bake input delivery not confirmed")
	}
	_, err = builder.checkBuildVM(ctx, vm)
	return err
}

type canaryEvidence struct {
	Arch, Digest, GuestDigest, Release, Contract string
	CPUMillis, MemoryBytes, ScratchBytes         int64
	Tools                                        map[string]string
}

func (builder *NativeBuilder) prepareAndVerify(ctx context.Context, input BuildInput, binary artifact) (ready VerifiedImage, err error) {
	if input.LockDigest != builder.lockDigest || input.Key != input.CacheKey() || binary.digest != input.BinaryDigest {
		return ready, errors.New("image build input does not match pinned toolchain")
	}
	build, err := builder.bake(ctx, input, binary)
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		err = errors.Join(err, builder.cleanupVM(cleanup, build, false))
	}()
	if err != nil {
		return ready, err
	}
	if err := builder.cleanupVM(ctx, build, true); err != nil {
		return ready, err
	}
	image, _, err := builder.createStagingImage(ctx, input, build)
	if image.Name != "" {
		ready.Image = image
	}
	if err != nil {
		return ready, err
	}
	key, err := prepareKey()
	if err != nil {
		return ready, err
	}
	canaryCtx, stop := context.WithTimeout(ctx, builder.config.PerGuestLimit)
	defer stop()
	canary, err := builder.makeVM(canaryCtx, input, image, "canary", func(challenge string) []metadataItem {
		return []metadataItem{{"pulse-phase", "canary"}, {"pulse-challenge", challenge}, {"pulse-prepare-key", preparePublic(key)}}
	})
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		err = errors.Join(err, builder.cleanupVM(cleanup, canary, false))
	}()
	if err != nil {
		return ready, err
	}
	record, err := builder.serialLine(canaryCtx, canary, readinessPrefix+" "+canary.Challenge+" ")
	if err != nil {
		return ready, err
	}
	evidence, err := builder.verifyCanary(canaryCtx, canary, key, record, input.Profile.Arch, binary.digest)
	if err != nil {
		return ready, err
	}
	ready = VerifiedImage{Profile: input.Profile, Image: image, Ubuntu: input.Ubuntu, Commit: input.Commit, Digest: binary.digest, BuildKey: input.Key, CPUMillis: evidence.CPUMillis, MemoryBytes: evidence.MemoryBytes, ScratchBytes: evidence.ScratchBytes, Tools: evidence.Tools, Capabilities: []string{}, VerifiedAt: time.Now().UTC()}
	return ready, nil
}

func (builder *NativeBuilder) verifyCanary(ctx context.Context, vm preparationResource, key *ecdh.PrivateKey, record, arch, digest string) (canaryEvidence, error) {
	var evidence canaryEvidence
	public, ciphertext, found := strings.Cut(record, " ")
	if !found || len(public) != 43 {
		return evidence, errors.New("malformed canary serial proof")
	}
	payload, err := openPreparation(key, public, "canary:"+vm.Challenge, ciphertext)
	if err != nil {
		return evidence, errors.New("unreadable canary serial proof")
	}
	defer clear(payload)
	var proof sealedCanary
	if json.Unmarshal(payload, &proof) != nil || len(proof.Report) > 8192 || proof.Token == "" || len(proof.Token) > 16384 {
		return evidence, errors.New("malformed canary serial proof")
	}
	identity, err := builder.identity.Verify(ctx, proof.Token, canaryAudience(vm.Challenge, proof.Report))
	if err != nil || !matchesIdentity(identity, Attempt{Scope: vm.Scope}, vm.InstanceID) {
		return evidence, errors.New("canary proof is not signed by the exact instance identity")
	}
	if json.Unmarshal(proof.Report, &evidence) != nil || evidence.Digest != digest || evidence.GuestDigest != builder.guestDigest[arch] || evidence.Arch != arch || evidence.Release != "26.04" || evidence.Contract != imageContract || len(evidence.Tools) != 17 {
		return evidence, errors.New("candidate canary evidence did not match the locked Ubuntu build")
	}
	return evidence, nil
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func bakeScript(arch, args, c2jDigest, guestDigest, challenge string) string {
	nixArch := "x86_64"
	if arch == "arm64" {
		nixArch = "aarch64"
	}
	packageArguments := []string{}
	for _, name := range lockedPackages {
		packageArguments = append(packageArguments, shellQuote("github:NixOS/nixpkgs/"+nixpkgsRevision+"#"+name))
	}
	return strings.NewReplacer("@ARCH@", nixArch, "@NIXVERSION@", nixVersion, "@NIXDIGEST@", nixSHA256[arch], "@PACKAGES@", strings.Join(packageArguments, " "), "@INPUT_ARGS@", shellQuote(args), "@INPUT_SCRIPT@", bakeInputScript, "@C2JDIGEST@", c2jDigest, "@GUESTDIGEST@", guestDigest, "@CHALLENGE@", challenge, "@UID@", strconv.Itoa(WorkerUID), "@GID@", strconv.Itoa(WorkerGID), "@HOME@", WorkerHome, "@SERVICE@", guestService, "@DISPATCH@", dispatchGuest).Replace(bakeTemplate)
}

const bakeTemplate = `#!/bin/bash
set -euo pipefail
umask 022
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
[ "$(uname -m)" = @ARCH@ ]
. /etc/os-release
[ "$ID" = ubuntu ] && [ "$VERSION_ID" = 26.04 ]
if [ -e /opt/pulse-gce/build-in-progress ]; then exit 1; fi
install -d -m 0755 /opt/pulse-gce/bin
: > /opt/pulse-gce/build-in-progress
build=$(mktemp -d)
trap 'rm -rf -- "$build"' EXIT
cd "$build"
fetch() { curl --noproxy '*' --proto '=https' --retry 2 --fail --silent --show-error --max-time 300 "$1" -o "$3"; printf '%s  %s\n' "$2" "$3" | sha256sum --check --status; }
fetch https://releases.nixos.org/nix/nix-@NIXVERSION@/nix-@NIXVERSION@-@ARCH@-linux.tar.xz @NIXDIGEST@ nix.tar.xz
tar -xJf nix.tar.xz
./nix-@NIXVERSION@-@ARCH@-linux/install --daemon --yes --no-channel-add
export PATH=/nix/var/nix/profiles/default/bin:$PATH
printf '%s\n' 'experimental-features = nix-command flakes' 'trusted-users = root' 'sandbox = true' >> /etc/nix/nix.conf
systemctl restart nix-daemon.service
nix profile install --profile /opt/pulse-gce/tools @PACKAGES@
ulimit -c 0
cat >input.cjs <<'PULSE_INPUT'
@INPUT_SCRIPT@
PULSE_INPUT
/opt/pulse-gce/tools/bin/node input.cjs @INPUT_ARGS@
printf '%s  %s\n' @C2JDIGEST@ c2j @GUESTDIGEST@ guest | sha256sum --check --status
install -m 0755 c2j guest /opt/pulse-gce/bin/
/opt/pulse-gce/bin/c2j run with-lease --help >/dev/null
groupadd -g @GID@ pulse-worker
useradd -u @UID@ -g @GID@ --create-home --home-dir @HOME@ --shell /usr/sbin/nologin pulse-worker
chmod 0700 @HOME@
ln -sf /opt/pulse-gce/tools/bin/iptables /usr/local/sbin/iptables
ln -sf /opt/pulse-gce/tools/bin/ip6tables /usr/local/sbin/ip6tables
cat >/opt/pulse-gce/bin/supervise <<'PULSE_DISPATCH'
@DISPATCH@
PULSE_DISPATCH
chmod 0755 /opt/pulse-gce/bin/supervise
cat >/etc/systemd/system/pulse-gce.service <<'PULSE_SERVICE'
@SERVICE@
PULSE_SERVICE
systemctl daemon-reload
systemctl enable pulse-gce.service
systemctl disable --now ssh.service ssh.socket 2>/dev/null || true
rm -f /etc/ssh/ssh_host_* /var/lib/dbus/machine-id /root/.ssh/authorized_keys
truncate -s 0 /etc/machine-id
cloud-init clean --logs --seed
cd /
rm -rf -- "$build" /var/cache/google-startup-scripts /root/.cache/nix
trap - EXIT
rm -f /opt/pulse-gce/build-in-progress
sync
serial=/dev/ttyS0
if [ -c /dev/ttyAMA0 ]; then serial=/dev/ttyAMA0; fi
printf 'PULSE_GCE_BAKE_V1 %s %s ready\n' '@CHALLENGE@' '@C2JDIGEST@' >"$serial"
`
