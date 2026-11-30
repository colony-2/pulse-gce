package pulsegce

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"time"
)

type Profile struct {
	Base    string `json:"base"`
	Arch    string `json:"arch"`
	Family  string `json:"ubuntu_family"`
	Machine string `json:"machine"`
	DiskGiB int64  `json:"disk_gib"`
}

func Profiles() []Profile {
	return []Profile{
		{"ubuntu-26.04-arm64", "arm64", "ubuntu-2604-lts-arm64", "n4a-highcpu-2", 30},
		{"ubuntu-26.04-amd64", "amd64", "ubuntu-2604-lts-amd64", "n4d-highcpu-2", 30},
	}
}

type ImageRef struct {
	Project string `json:"project"`
	Name    string `json:"name"`
	ID      string `json:"id"`
}

type VerifiedImage struct {
	Profile
	Image        ImageRef          `json:"image"`
	Ubuntu       ImageRef          `json:"ubuntu"`
	Commit       string            `json:"c2j_commit"`
	Digest       string            `json:"c2j_sha256"`
	BuildKey     string            `json:"build_key"`
	CPUMillis    int64             `json:"cpu_millis"`
	MemoryBytes  int64             `json:"memory_bytes"`
	ScratchBytes int64             `json:"scratch_bytes"`
	Tools        map[string]string `json:"tools"`
	Capabilities []string          `json:"capabilities"`
	VerifiedAt   time.Time         `json:"verified_at"`
}

type Generation struct {
	Project        string                     `json:"project"`
	Zone           string                     `json:"zone"`
	Subnet         string                     `json:"subnet"`
	Selector       string                     `json:"selector"`
	Commit         string                     `json:"commit"`
	Images         []VerifiedImage            `json:"images"`
	Settings       map[string]json.RawMessage `json:"settings,omitempty"`
	SettingsSource string                     `json:"settings_source,omitempty"`
}

type PreparationFailure struct {
	At            time.Time `json:"at"`
	Stage         string    `json:"stage"`
	Base          string    `json:"base,omitempty"`
	Commit        string    `json:"c2j_commit,omitempty"`
	Reason        string    `json:"reason"`
	CleanupFailed bool      `json:"cleanup_failed,omitempty"`
}

var (
	commitPattern = regexp.MustCompile(`^(?:[0-9a-f]{40}|[0-9a-f]{64})$`)
	digestPattern = regexp.MustCompile(`^[0-9a-f]{64}$`)
	numericID     = regexp.MustCompile(`^[1-9][0-9]{0,19}$`)
	resourceName  = regexp.MustCompile(`^[a-z][a-z0-9-]{0,62}$`)
)

func (ref ImageRef) valid() bool {
	return resourceName.MatchString(ref.Project) && resourceName.MatchString(ref.Name) && numericID.MatchString(ref.ID)
}

func (image VerifiedImage) valid(profile Profile, commit string) bool {
	return image.Profile == profile && image.Commit == commit && image.Image.valid() && image.Ubuntu.valid() && image.Ubuntu.Project == "ubuntu-os-cloud" &&
		digestPattern.MatchString(image.BuildKey) && digestPattern.MatchString(image.Digest) && !image.VerifiedAt.IsZero() &&
		image.CPUMillis > 0 && image.CPUMillis <= 2000 && image.MemoryBytes > 0 && image.MemoryBytes <= 4<<30 && image.ScratchBytes > 0 && image.ScratchBytes <= profile.DiskGiB<<30 && len(image.Tools) > 0
}

func (generation Generation) validate() error {
	profiles := Profiles()
	if !resourceName.MatchString(generation.Project) || !resourceName.MatchString(generation.Zone) || generation.Subnet == "" || !commitPattern.MatchString(generation.Commit) || len(generation.Images) != len(profiles) {
		return errors.New("invalid prepared generation")
	}
	for index, profile := range profiles {
		image := generation.Images[index]
		if image.Image.Project != generation.Project || !image.valid(profile, generation.Commit) {
			return fmt.Errorf("invalid verification evidence for %s", profile.Base)
		}
	}
	return nil
}

type BuildInput struct {
	Profile    Profile
	Ubuntu     ImageRef
	Commit     string
	LockDigest string
	Key        string
}

func (input BuildInput) CacheKey() string {
	input.Key = ""
	data, _ := json.Marshal(input)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

type VersionResolver interface {
	Resolve(context.Context, string) (string, error)
}

type ImageBuilder interface {
	ResolveUbuntu(context.Context, Profile) (ImageRef, error)
	Available(context.Context, VerifiedImage) (bool, error)
	PrepareAndVerify(context.Context, BuildInput) (VerifiedImage, error)
	Abandon(context.Context, VerifiedImage) error
}

type Preparation struct {
	Project, Zone, Subnet string
	Selector, LockDigest  string
	PerGuestLimit         time.Duration
	Settings              map[string]json.RawMessage
	SettingsSource        string
	Progress              func(string)
}

func Prepare(ctx context.Context, store *Store, resolver VersionResolver, builder ImageBuilder, request Preparation) (generation Generation, resultErr error) {
	unlock, err := store.lock("catalog.lock")
	if err != nil {
		return Generation{}, err
	}
	defer unlock()
	failure := PreparationFailure{Stage: "validate_request", Reason: "invalid preparation settings"}
	defer func() {
		if resultErr == nil {
			return
		}
		failure.At = store.now().UTC()
		if errors.Is(resultErr, context.DeadlineExceeded) {
			failure.Reason = "preparation deadline exceeded"
		} else if errors.Is(resultErr, context.Canceled) {
			failure.Reason = "preparation canceled"
		}
		persist, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		resultErr = errors.Join(resultErr, store.recordPreparationFailure(persist, request, failure))
	}()
	if request.PerGuestLimit <= 0 || !digestPattern.MatchString(request.LockDigest) {
		return Generation{}, errors.New("positive preparation stage limit and a locked toolchain digest are required")
	}
	report := func(text string) {
		if request.Progress != nil {
			request.Progress(text)
		}
	}
	report("Resolving the c2j selector")
	failure.Stage, failure.Reason = "resolve_c2j", "could not resolve a verified immutable commit"
	commit, err := resolver.Resolve(ctx, request.Selector)
	if err != nil {
		return Generation{}, err
	}
	if !commitPattern.MatchString(commit) {
		return Generation{}, errors.New("resolver did not return an immutable commit")
	}
	failure.Commit = commit
	failure.Stage, failure.Reason = "reconcile", "previous preparation resources need reconciliation"
	if reconciler, ok := builder.(interface{ Reconcile(context.Context) error }); ok {
		if err := reconciler.Reconcile(ctx); err != nil {
			return Generation{}, err
		}
	}
	candidate := Generation{Project: request.Project, Zone: request.Zone, Subnet: request.Subnet, Selector: request.Selector, Commit: commit, Settings: request.Settings, SettingsSource: request.SettingsSource}
	failure.Stage, failure.Reason = "read_catalog", "could not read the verified image cache"
	generations, err := store.generations(ctx)
	if err != nil {
		return Generation{}, err
	}
	created := []VerifiedImage{}
	published := false
	defer func() {
		if !published {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Minute)
			defer cancel()
			for _, image := range created {
				if err := builder.Abandon(cleanup, image); err != nil {
					failure.CleanupFailed = true
					resultErr = errors.Join(resultErr, err)
				}
			}
		}
	}()
	for _, profile := range Profiles() {
		failure.Base = profile.Base
		failure.Stage, failure.Reason = "resolve_ubuntu", "could not verify the Ubuntu source image identity"
		report("Checking source and cache for " + profile.Base)
		ubuntu, resolveErr := builder.ResolveUbuntu(ctx, profile)
		if resolveErr != nil {
			return Generation{}, resolveErr
		}
		if !ubuntu.valid() || ubuntu.Project != "ubuntu-os-cloud" {
			return Generation{}, errors.New("invalid Ubuntu source image identity")
		}
		input := BuildInput{Profile: profile, Ubuntu: ubuntu, Commit: commit, LockDigest: request.LockDigest}
		input.Key = input.CacheKey()
		failure.Stage, failure.Reason = "check_cached_image", "could not check a matching cached image"
		var reuse *VerifiedImage
		for _, prior := range generations {
			if prior.Project != candidate.Project || prior.Zone != candidate.Zone || prior.Subnet != candidate.Subnet {
				continue
			}
			for _, known := range prior.Images {
				if known.BuildKey != input.Key || !known.valid(profile, commit) || known.Ubuntu != ubuntu {
					continue
				}
				available, checkErr := builder.Available(ctx, known)
				if checkErr != nil {
					return Generation{}, checkErr
				}
				if available {
					copy := known
					reuse = &copy
					break
				}
			}
			if reuse != nil {
				break
			}
		}
		if reuse != nil {
			report("Reusing verified " + profile.Base)
			candidate.Images = append(candidate.Images, *reuse)
			continue
		}
		report("Preparing and verifying " + profile.Base)
		failure.Stage, failure.Reason = "prepare_and_verify", "image build or canary verification failed"
		stage, cancel := context.WithTimeout(ctx, 2*request.PerGuestLimit)
		ready, buildErr := builder.PrepareAndVerify(stage, input)
		cancel()
		if ready.Image.valid() && !slices.ContainsFunc(generations, func(previous Generation) bool {
			return slices.ContainsFunc(previous.Images, func(image VerifiedImage) bool { return image.Image == ready.Image })
		}) {
			created = append(created, ready)
		}
		if buildErr != nil {
			return Generation{}, buildErr
		}
		if ready.BuildKey != input.Key || ready.Ubuntu != input.Ubuntu || !ready.valid(profile, commit) {
			failure.Reason = "verification evidence does not match build inputs"
			return Generation{}, fmt.Errorf("verification evidence does not match build inputs for %s", profile.Base)
		}
		candidate.Images = append(candidate.Images, ready)
	}
	failure.Base = ""
	failure.Stage, failure.Reason = "activate", "could not activate the verified image pair"
	if err := candidate.validate(); err != nil {
		return Generation{}, err
	}
	report("Activating both verified profiles")
	if err := store.activate(ctx, candidate); err != nil {
		return Generation{}, err
	}
	published = true
	return candidate, nil
}
