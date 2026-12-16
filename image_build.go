package pulsegce

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"debug/elf"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

const nixpkgsRevision = "39ad350a0602fa0a58a544344e3e9187526ea45c"
const nixVersion = "2.30.2"
const readinessPrefix = "PULSE_GCE_CANARY_V1"

var nixSHA256 = map[string]string{
	"amd64": "a53ceb24793488510f67baaed59dc7c049af6d3c7683cd7760274f7a1bec7b2ab9c",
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
	Endpoint, Bind      string
	TLS                 tls.Certificate
	GuestBinaries       map[string]string
	PerGuestLimit       time.Duration
	ImageProject, Owner string
}

type NativeBuilder struct {
	compute     *RESTCompute
	store       *Store
	config      NativeBuildConfig
	assets      *assetServer
	temp        string
	guestDigest map[string]string
	lockDigest  string
	checkout    string
	commit      string
}

type artifact struct{ path, digest string }
type assetServer struct {
	mu       sync.RWMutex
	files    map[string]artifact
	canaries map[string]preparationResource
	endpoint string
	server   *http.Server
	listener net.Listener
}

func (server *assetServer) ServeHTTP(writer http.ResponseWriter, request *http.Request) {
	if challenge, found := strings.CutPrefix(request.URL.Path, "/prepare-canary/"); found {
		server.authenticateCanary(writer, request, challenge)
		return
	}
	if request.Method != http.MethodGet {
		writer.WriteHeader(http.StatusMethodNotAllowed)
		return
	}
	server.mu.RLock()
	asset, found := server.files[request.URL.Path]
	server.mu.RUnlock()
	if !found {
		http.NotFound(writer, request)
		return
	}
	http.ServeFile(writer, request, asset.path)
}
func (server *assetServer) register(asset artifact) string {
	path := "/prepare-artifacts/" + asset.digest
	server.mu.Lock()
	server.files[path] = asset
	server.mu.Unlock()
	return server.endpoint + path
}

func NewNativeBuilder(config NativeBuildConfig, store *Store, compute *RESTCompute) (*NativeBuilder, error) {
	endpoint, err := url.Parse(config.Endpoint)
	if err != nil || endpoint.Scheme != "https" || endpoint.Hostname() == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") || config.Bind == "" || len(config.TLS.Certificate) == 0 || !strings.Contains(config.BuildAccount, "@") || config.BuildAccount == config.Scope.GuestAccount || !resourceName.MatchString(config.Scope.Project) || !resourceName.MatchString(config.Scope.Zone) || !numericID.MatchString(config.Scope.ProjectNumber) || config.Scope.Subnet == "" || !strings.Contains(config.Scope.GuestAccount, "@") || config.PerGuestLimit <= 0 {
		return nil, errors.New("invalid authorized preparation scope, separate build/worker accounts, or private artifact server configuration")
	}
	if config.ImageProject != "" && (!resourceName.MatchString(config.ImageProject) || config.ImageProject == config.Scope.Project || config.Owner == "") || config.ImageProject == "" && store == nil {
		return nil, errors.New("invalid image publication project or missing legacy store")
	}
	tmp, err := os.MkdirTemp("", "pulse-gce-build-")
	if err != nil {
		return nil, err
	}
	builder := &NativeBuilder{store: store, compute: compute, config: config, temp: tmp, guestDigest: map[string]string{}}
	success := false
	defer func() {
		if !success {
			_ = builder.Close()
		}
	}()
	lock := sha256.New()
	fmt.Fprintf(lock, "%s\n%s\n%s\n%s\n%s\n%s", nixpkgsRevision, nixVersion, strings.Join(lockedPackages, ","), guestService, dispatchGuest, bakeTemplate)
	compiler, err := buildCommand(context.Background(), tmp, []string{"GOTOOLCHAIN=local"}, "go", "env", "GOVERSION")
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
	listener, err := net.Listen("tcp", config.Bind)
	if err != nil {
		return nil, err
	}
	assets := &assetServer{files: map[string]artifact{}, canaries: map[string]preparationResource{}, endpoint: strings.TrimSuffix(config.Endpoint, "/"), listener: listener}
	assets.server = &http.Server{Handler: assets, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 2 * time.Minute, TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{config.TLS}}}
	builder.assets = assets
	go func() { _ = assets.server.ServeTLS(listener, "", "") }()
	success = true
	return builder, nil
}

func (builder *NativeBuilder) LockDigest() string { return builder.lockDigest }
func (builder *NativeBuilder) Close() error {
	if builder.assets != nil {
		_ = builder.assets.server.Close()
		_ = builder.assets.listener.Close()
	}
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
			if _, err := buildCommand(ctx, directory, nil, "git", args...); err != nil {
				return artifact{}, err
			}
		}
		actual, err := buildCommand(ctx, directory, nil, "git", "rev-parse", "HEAD")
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
	if _, err := buildCommand(ctx, builder.checkout, []string{"GOOS=linux", "GOARCH=" + input.Profile.Arch, "CGO_ENABLED=0", "GOWORK=off", "GOFLAGS=", "GOTOOLCHAIN=local"}, "go", "build", "-mod=readonly", "-trimpath", "-buildvcs=true", "-o", binary, "./cmd/c2j"); err != nil {
		return artifact{}, err
	}
	provenance, err := buildCommand(ctx, builder.checkout, nil, "go", "version", "-m", binary)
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

func (builder *NativeBuilder) currentImage(ctx context.Context, ref ImageRef) (restImage, error) {
	var image restImage
	err := builder.compute.request(ctx, http.MethodGet, builder.compute.endpoint+global(ref.Project, "images", ref.Name), nil, &image)
	return image, err
}
func (builder *NativeBuilder) Available(ctx context.Context, ready VerifiedImage) (bool, error) {
	image, err := builder.currentImage(ctx, ready.Image)
	if errors.Is(err, ErrResourceNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return image.ID == ready.Image.ID && image.Status == "READY" && archMatches(ready.Arch, image.Architecture) && image.Labels["pulse-build"] == ready.BuildKey[:62], nil
}

type preparationResource struct {
	Key, Challenge, Name, InstanceID, DiskID, SourceID, ImageID string
	Kind                                                        string
	Scope                                                       Scope
}

func (builder *NativeBuilder) persist(ctx context.Context, resource preparationResource) error {
	if builder.store == nil {
		return nil
	}
	raw, err := json.Marshal(resource)
	if err != nil {
		return err
	}
	_, err = builder.store.db.ExecContext(ctx, `INSERT INTO preparation_resources VALUES (?,?) ON CONFLICT(key) DO UPDATE SET body=excluded.body`, resource.Key, raw)
	return err
}
func (builder *NativeBuilder) remove(ctx context.Context, resource preparationResource) error {
	if builder.store == nil {
		return nil
	}
	_, err := builder.store.db.ExecContext(ctx, `DELETE FROM preparation_resources WHERE key=?`, resource.Key)
	return err
}

func (builder *NativeBuilder) Reconcile(ctx context.Context) error {
	rows, err := builder.store.db.QueryContext(ctx, `SELECT body FROM preparation_resources`)
	if err != nil {
		return err
	}
	var resources []preparationResource
	for rows.Next() {
		var raw []byte
		var found preparationResource
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		if err := json.Unmarshal(raw, &found); err != nil {
			rows.Close()
			return err
		}
		resources = append(resources, found)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return err
	}
	generations, err := builder.store.generations(ctx)
	if err != nil {
		return err
	}
	for _, resource := range resources {
		if resource.Scope.Project != builder.config.Scope.Project || resource.Scope.Zone != builder.config.Scope.Zone {
			continue
		}
		if resource.Kind == "image" {
			retained := false
			for _, generation := range generations {
				for _, image := range generation.Images {
					if image.Image.Name == resource.Name && image.Image.Project == resource.Scope.Project && image.Image.ID == resource.ImageID {
						retained = true
					}
				}
			}
			if retained {
				if err := builder.remove(ctx, resource); err != nil {
					return err
				}
				continue
			}
			if err := builder.discardImage(ctx, resource); err != nil {
				return err
			}
			continue
		}
		if err := builder.cleanupVM(ctx, resource, false); err != nil {
			return err
		}
	}
	return nil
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
	}
	if err := builder.persist(ctx, resource); err != nil {
		return resource, err
	}
	timer := builder.config.PerGuestLimit + 3*time.Minute
	req := instanceRequest(resource.Name, input.Profile, resource.Scope, source, phase != "bake", resource.Challenge, timer, body(challenge))
	if phase == "canary" {
		req["serviceAccounts"] = []any{map[string]any{"email": builder.config.Scope.GuestAccount, "scopes": []string{}}}
	}
	operation, err := builder.compute.insert(ctx, resource.Scope, request, req)
	if err != nil {
		return resource, err
	}
	operation, err = builder.await(ctx, resource.Scope, operation, false)
	confirmed := builder.config.ImageProject == "" || operation.Done && matchesCloudOperation(operation, Attempt{Scope: resource.Scope, VM: resource.Name, RequestID: request})
	if confirmed && numericID.MatchString(operation.TargetID) {
		resource.InstanceID = operation.TargetID
		if saveErr := builder.persist(ctx, resource); saveErr != nil {
			return resource, saveErr
		}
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
	return resource, builder.persist(ctx, resource)
}

func (builder *NativeBuilder) cleanupVM(ctx context.Context, resource preparationResource, retainDisk bool) error {
	if resource.Name == "" {
		return nil
	}
	issue := func() error {
		if builder.store == nil {
			return fmt.Errorf("preparation resources unresolved for %s; verify exact resources with authorized controls", resource.Name)
		}
		return fmt.Errorf("owned preparation resources unresolved for %s; check the private preparation journal", resource.Name)
	}
	if builder.config.ImageProject != "" && (!numericID.MatchString(resource.InstanceID) || !numericID.MatchString(resource.DiskID)) {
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
		if builder.config.ImageProject != "" {
			disk, err := builder.compute.Disk(ctx, resource.Scope, resource.Name)
			if err != nil || disk.Challenge != resource.Challenge || disk.ID != resource.DiskID || disk.SourceImageID != resource.SourceID || machine.OtherAutoDelete || machine.BootDisk != resource.Name {
				return issue()
			}
		}
		if resource.InstanceID == "" {
			resource.InstanceID = machine.ID
			if err := builder.persist(ctx, resource); err != nil {
				return err
			}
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
			return builder.remove(ctx, resource)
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

func (builder *NativeBuilder) serialLine(ctx context.Context, vm preparationResource, prefix string) (string, error) {
	var offset string
	pending := ""
	for {
		var output struct{ Contents, Next string }
		target := builder.compute.endpoint + zonal(vm.Scope, "instances", vm.Name) + "/serialPort?port=1"
		if offset != "" {
			target += "&start=" + url.QueryEscape(offset)
		}
		if err := builder.compute.request(ctx, http.MethodGet, target, nil, &output); err != nil {
			return "", err
		}
		if len(pending)+len(output.Contents) > 1<<20 {
			pending = ""
		}
		pending += output.Contents
		for {
			line, remainder, ok := strings.Cut(pending, "\n")
			if !ok {
				break
			}
			pending = remainder
			if strings.HasPrefix(line, prefix) {
				return strings.TrimSpace(strings.TrimPrefix(line, prefix)), nil
			}
		}
		offset = output.Next
		if !wait(ctx, 2*time.Second) {
			return "", ctx.Err()
		}
	}
}

func (builder *NativeBuilder) stop(ctx context.Context, resource preparationResource) error {
	machine, err := builder.compute.Instance(ctx, resource.Scope, resource.Name)
	if err != nil || machine.ID != resource.InstanceID || machine.Challenge != resource.Challenge {
		return errors.New("cannot verify builder identity before stopping")
	}
	var result restOperation
	if err := builder.compute.request(ctx, http.MethodPost, builder.compute.endpoint+zonal(resource.Scope, "instances", resource.Name)+"/stop", nil, &result); err != nil {
		return err
	}
	_, err = builder.await(ctx, resource.Scope, result.operation(), false)
	return err
}

func (builder *NativeBuilder) bake(ctx context.Context, input BuildInput, binary artifact) (vm preparationResource, err error) {
	asset := artifact{filepath.Join(builder.temp, "supervisor-"+input.Profile.Arch), builder.guestDigest[input.Profile.Arch]}
	c2jURL, guestURL := builder.assets.register(binary), builder.assets.register(asset)
	guestCtx, cancel := context.WithTimeout(ctx, builder.config.PerGuestLimit)
	defer cancel()
	vm, err = builder.makeVM(guestCtx, input, input.Ubuntu, "bake", func(challenge string) []metadataItem {
		return []metadataItem{{"pulse-phase", "bake"}, {"startup-script", bakeScript(input.Profile.Arch, c2jURL, binary.digest, guestURL, asset.digest, challenge)}}
	})
	if err != nil {
		return vm, err
	}
	if _, err := builder.serialLine(guestCtx, vm, "PULSE_GCE_BAKE_V1 "+vm.Challenge+" "+binary.digest+" "); err != nil {
		return vm, err
	}
	return vm, builder.stop(guestCtx, vm)
}

type canaryEvidence struct {
	Arch, Digest, Release, Contract      string
	CPUMillis, MemoryBytes, ScratchBytes int64
	Tools                                map[string]string
}

func (builder *NativeBuilder) PrepareAndVerify(ctx context.Context, input BuildInput) (ready VerifiedImage, err error) {
	if input.LockDigest != builder.lockDigest || input.Key != input.CacheKey() {
		return ready, errors.New("image build input does not match pinned toolchain")
	}
	binary, err := builder.buildC2J(ctx, input)
	if err != nil {
		return ready, err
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
	image, _, err := builder.createImage(ctx, input, build)
	if image.valid() {
		ready.Image = image
	}
	if err != nil {
		return ready, err
	}
	canaryCtx, stop := context.WithTimeout(ctx, builder.config.PerGuestLimit)
	defer stop()
	canary, err := builder.makeVM(canaryCtx, input, image, "canary", func(challenge string) []metadataItem {
		return []metadataItem{{"pulse-phase", "canary"}, {"pulse-challenge", challenge}, {"pulse-endpoint", builder.assets.endpoint}}
	})
	defer func() {
		cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
		defer cancel()
		err = errors.Join(err, builder.cleanupVM(cleanup, canary, false))
	}()
	if err != nil {
		return ready, err
	}
	builder.assets.mu.Lock()
	builder.assets.canaries[canary.Challenge] = canary
	builder.assets.mu.Unlock()
	defer func() {
		builder.assets.mu.Lock()
		delete(builder.assets.canaries, canary.Challenge)
		builder.assets.mu.Unlock()
	}()
	evidenceJSON, err := builder.serialLine(canaryCtx, canary, readinessPrefix+" "+canary.Challenge+" ")
	if err != nil {
		return ready, err
	}
	var evidence canaryEvidence
	if json.Unmarshal([]byte(evidenceJSON), &evidence) != nil || evidence.Digest != binary.digest || evidence.Arch != input.Profile.Arch || evidence.Release != "26.04" || len(evidence.Tools) < 17 {
		return ready, errors.New("candidate canary evidence did not match the locked Ubuntu build")
	}
	if builder.config.ImageProject != "" && evidence.Contract != imageContract {
		return ready, errors.New("canary does not implement the cloud handoff contract")
	}
	ready = VerifiedImage{Profile: input.Profile, Image: image, Ubuntu: input.Ubuntu, Commit: input.Commit, Digest: binary.digest, BuildKey: input.Key, CPUMillis: evidence.CPUMillis, MemoryBytes: evidence.MemoryBytes, ScratchBytes: evidence.ScratchBytes, Tools: evidence.Tools, Capabilities: []string{}, VerifiedAt: time.Now().UTC()}
	return ready, nil
}

func (builder *NativeBuilder) createImage(ctx context.Context, input BuildInput, build preparationResource) (ImageRef, preparationResource, error) {
	if builder.config.ImageProject != "" {
		return builder.createStagingImage(ctx, input, build)
	}
	request, challenge, err := randomFence()
	if err != nil {
		return ImageRef{}, preparationResource{}, err
	}
	resource := preparationResource{Key: request, Scope: builder.config.Scope, Challenge: challenge, Kind: "image", Name: "pulse-" + input.Profile.Arch + "-" + input.Key[:16] + "-" + challenge[:12]}
	if err := builder.persist(ctx, resource); err != nil {
		return ImageRef{}, resource, err
	}
	source := "projects/" + build.Scope.Project + "/zones/" + build.Scope.Zone + "/disks/" + build.Name
	arch := "X86_64"
	if input.Profile.Arch == "arm64" {
		arch = "ARM64"
	}
	body := map[string]any{"name": resource.Name, "architecture": arch, "sourceDisk": source, "labels": map[string]string{attemptLabel: challenge, "pulse-build": input.Key[:62]}, "guestOsFeatures": []map[string]string{{"type": "GVNIC"}, {"type": "UEFI_COMPATIBLE"}}}
	var wire restOperation
	if err := builder.compute.request(ctx, http.MethodPost, builder.compute.endpoint+strings.TrimSuffix(global(resource.Scope.Project, "images", ""), "/")+"?requestId="+request, body, &wire); err != nil {
		return ImageRef{}, resource, err
	}
	operation, err := builder.await(ctx, resource.Scope, wire.operation(), true)
	if err != nil {
		return ImageRef{}, resource, err
	}
	resource.ImageID = operation.TargetID
	if err := builder.persist(ctx, resource); err != nil {
		return ImageRef{}, resource, err
	}
	ref := ImageRef{Project: resource.Scope.Project, Name: resource.Name, ID: resource.ImageID}
	image, err := builder.currentImage(ctx, ref)
	if err != nil || !ref.valid() || image.ID != ref.ID || image.Status != "READY" || image.Labels[attemptLabel] != resource.Challenge || !archMatches(input.Profile.Arch, image.Architecture) {
		return ref, resource, errors.New("built image identity or architecture could not be verified")
	}
	return ref, resource, nil
}

func (builder *NativeBuilder) Abandon(ctx context.Context, image VerifiedImage) error {
	rows, err := builder.store.db.QueryContext(ctx, `SELECT body FROM preparation_resources`)
	if err != nil {
		return err
	}
	var resource preparationResource
	for rows.Next() {
		var raw []byte
		var entry preparationResource
		if err := rows.Scan(&raw); err != nil {
			rows.Close()
			return err
		}
		if err := json.Unmarshal(raw, &entry); err != nil {
			rows.Close()
			return err
		}
		if entry.Kind == "image" && entry.ImageID == image.Image.ID && entry.Name == image.Image.Name && entry.Scope.Project == image.Image.Project {
			resource = entry
			break
		}
	}
	err = rows.Err()
	rows.Close()
	if err != nil || resource.Key == "" {
		return err
	}
	return builder.discardImage(ctx, resource)
}

func (builder *NativeBuilder) discardImage(ctx context.Context, resource preparationResource) error {
	issue := fmt.Errorf("image %s remains unresolved in preparation journal", resource.Name)
	for {
		image, err := builder.currentImage(ctx, ImageRef{Project: resource.Scope.Project, Name: resource.Name})
		if errors.Is(err, ErrResourceNotFound) {
			if resource.ImageID == "" {
				return issue
			}
			return builder.remove(ctx, resource)
		}
		if err != nil || !numericID.MatchString(image.ID) || image.Labels[attemptLabel] != resource.Challenge || resource.ImageID != "" && resource.ImageID != image.ID {
			return issue
		}
		if resource.ImageID == "" {
			resource.ImageID = image.ID
			if err := builder.persist(ctx, resource); err != nil {
				return err
			}
		}
		if err := ignoreMissing(builder.compute.request(ctx, http.MethodDelete, builder.compute.endpoint+global(resource.Scope.Project, "images", resource.Name), nil, nil)); err != nil {
			return issue
		}
		if !wait(ctx, time.Second) {
			return issue
		}
	}
}

func shellQuote(value string) string { return "'" + strings.ReplaceAll(value, "'", "'\"'\"'") + "'" }

func bakeScript(arch, c2jURL, c2jDigest, guestURL, guestDigest, challenge string) string {
	nixArch := "x86_64"
	if arch == "arm64" {
		nixArch = "aarch64"
	}
	packageArguments := []string{}
	for _, name := range lockedPackages {
		packageArguments = append(packageArguments, shellQuote("github:NixOS/nixpkgs/"+nixpkgsRevision+"#"+name))
	}
	return strings.NewReplacer("@ARCH@", nixArch, "@NIXVERSION@", nixVersion, "@NIXDIGEST@", nixSHA256[arch], "@PACKAGES@", strings.Join(packageArguments, " "), "@C2JURL@", shellQuote(c2jURL), "@C2JDIGEST@", c2jDigest, "@GUESTURL@", shellQuote(guestURL), "@GUESTDIGEST@", guestDigest, "@CHALLENGE@", challenge, "@UID@", strconv.Itoa(WorkerUID), "@GID@", strconv.Itoa(WorkerGID), "@HOME@", WorkerHome, "@SERVICE@", guestService, "@DISPATCH@", dispatchGuest).Replace(bakeTemplate)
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
fetch @C2JURL@ @C2JDIGEST@ c2j
fetch @GUESTURL@ @GUESTDIGEST@ guest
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

func (server *assetServer) authenticateCanary(writer http.ResponseWriter, request *http.Request, challenge string) {
	if request.Method != http.MethodPost || !digestPattern.MatchString(challenge+challenge) {
		writer.WriteHeader(http.StatusBadRequest)
		return
	}
	bearer, found := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if !found || bearer == "" || len(bearer) > 16384 {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	server.mu.RLock()
	resource, registered := server.canaries[challenge]
	server.mu.RUnlock()
	if !registered {
		writer.WriteHeader(http.StatusConflict)
		return
	}
	identity, err := (GoogleIdentity{}).Verify(request.Context(), bearer, server.endpoint+request.URL.Path)
	if err != nil || !matchesIdentity(identity, Attempt{Scope: resource.Scope}, resource.InstanceID) {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}
