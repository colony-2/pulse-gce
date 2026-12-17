package pulsegce

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"strconv"
	"strings"
	"time"
)

func (builder *NativeBuilder) PublishCloud(ctx context.Context, resolver VersionResolver, selector string, refresh bool) ([]VerifiedImage, error) {
	commit, err := resolver.Resolve(ctx, selector)
	if err != nil {
		return nil, err
	}
	if len(commit) != 40 || !commitPattern.MatchString(commit) {
		return nil, errors.New("invalid immutable commit for publication")
	}
	ready := []VerifiedImage{}
	var failures error
	var selected []publishedImage
	if !refresh {
		selected, err = discoverImages(ctx, builder.compute, builder.config.ImageProject, groupScope(builder.config.Scope, builder.config.Owner))
		if err != nil {
			return nil, fmt.Errorf("read selected images: %w", err)
		}
	}
	for _, profile := range Profiles() {
		if ctx.Err() != nil {
			return ready, errors.Join(failures, ctx.Err())
		}
		base, err := builder.ResolveUbuntu(ctx, profile)
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("%s Ubuntu lookup: %w", profile.Arch, err))
			continue
		}
		input := BuildInput{Profile: profile, Ubuntu: base, Commit: commit, LockDigest: builder.LockDigest()}
		binary, err := builder.buildC2J(ctx, input)
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("%s locked executable: %w", profile.Arch, err))
			continue
		}
		input.BinaryDigest = binary.digest
		input.Key = input.CacheKey()
		if image, matched := selectedMatch(selected, input); matched {
			current, err := builder.compute.cloudImage(ctx, image.ready.Image)
			observed, eligible := published(current, builder.config.ImageProject, groupScope(builder.config.Scope, builder.config.Owner))
			if err != nil || !eligible || !observed.same(image) {
				failures = errors.Join(failures, fmt.Errorf("%s selected image identity or provenance changed", profile.Arch))
				continue
			}
			ready = append(ready, image.ready)
			continue
		}
		image, err := builder.prepareAndVerify(ctx, input, binary)
		if err == nil {
			floor := cloudProfile(profile)
			if image.CPUMillis < floor.CPUMillis || image.MemoryBytes < floor.MemoryBytes || image.ScratchBytes < floor.ScratchBytes {
				err = errors.New("canary resources below the fixed image contract")
			} else {
				err = builder.publishImage(ctx, image)
			}
		}
		if err != nil {
			failures = errors.Join(failures, fmt.Errorf("%s publication failed (candidate %s ID %s): %w", profile.Arch, image.Image.Name, image.Image.ID, err))
			continue
		}
		ready = append(ready, image)
	}
	return ready, failures
}

func selectedMatch(images []publishedImage, input BuildInput) (publishedImage, bool) {
	for _, image := range images {
		if image.ready.Arch == input.Profile.Arch {
			return image, image.ready.BuildKey == input.Key && image.ready.Commit == input.Commit
		}
	}
	return publishedImage{}, false
}

func (builder *NativeBuilder) createStagingImage(ctx context.Context, input BuildInput, build preparationResource) (ImageRef, preparationResource, error) {
	disk, err := builder.compute.Disk(ctx, build.Scope, build.Name)
	numeric, parseErr := strconv.ParseUint(disk.ID, 10, 64)
	if err != nil || parseErr != nil || numeric == 0 || disk.ID != build.DiskID || disk.Challenge != build.Challenge || disk.SourceImageID != build.SourceID {
		return ImageRef{}, preparationResource{}, errors.New("cannot verify fresh builder disk for image naming")
	}
	requestID, nonce, err := randomFence()
	if err != nil {
		return ImageRef{}, preparationResource{}, err
	}
	project := builder.config.ImageProject
	group := groupScope(builder.config.Scope, builder.config.Owner)
	name := "pulse-i-" + input.Profile.Arch + "-" + strconv.FormatUint(numeric, 36) + "-" + nonce
	ref := ImageRef{Project: project, Name: name}
	resource := preparationResource{Key: requestID, Challenge: nonce, Kind: "image", Name: name, Scope: Scope{Project: project}}
	arch := "X86_64"
	if input.Profile.Arch == "arm64" {
		arch = "ARM64"
	}
	labels := map[string]string{attemptLabel: nonce, "pulse-scope": group, "pulse-contract": imageContract, "pulse-commit": input.Commit,
		"pulse-build-a": input.Key[:32], "pulse-build-b": input.Key[32:]}
	body := map[string]any{"name": name, "architecture": arch, "sourceDisk": strings.TrimPrefix(zonal(build.Scope, "disks", build.Name), "/"),
		"labels": labels, "guestOsFeatures": []map[string]string{{"type": "GVNIC"}, {"type": "UEFI_COMPATIBLE"}}}
	var wire restOperation
	path := strings.TrimSuffix(global(project, "images", ""), "/")
	if err := builder.compute.request(ctx, http.MethodPost, builder.compute.endpoint+path+"?requestId="+requestID, body, &wire); err != nil {
		return ref, resource, fmt.Errorf("staging insert for %s not confirmed; no replay: %w", name, err)
	}
	operation, err := builder.awaitImageOperation(ctx, ref, wire.operation())
	ref.ID, resource.ImageID = operation.TargetID, operation.TargetID
	if err != nil {
		return ref, resource, err
	}
	current, err := builder.compute.cloudImage(ctx, ref)
	checked, ok := staged(current, project, group)
	if err != nil || !ok || checked.ready.Image != ref || current.SourceDiskID != disk.ID || !maps.Equal(current.Labels, labels) {
		return ref, resource, errors.New("staged image identity and provenance not confirmed")
	}
	return ref, resource, nil
}

func (builder *NativeBuilder) awaitImageOperation(ctx context.Context, ref ImageRef, operation Operation) (Operation, error) {
	name := operation.Name
	for {
		if !resourceName.MatchString(name) || operation.Name != name || !cloudLink(operation.TargetLink, global(ref.Project, "images", ref.Name)) || ref.ID != "" && operation.TargetID != ref.ID {
			return operation, errors.New("image operation identity unconfirmed")
		}
		if operation.Done {
			if operation.Failed {
				return operation, errors.New("image operation failed")
			}
			return operation, nil
		}
		if !wait(ctx, time.Second) {
			return operation, ctx.Err()
		}
		var wire restOperation
		if err := builder.compute.request(ctx, http.MethodGet, builder.compute.endpoint+global(ref.Project, "operations", name), nil, &wire); err != nil {
			return operation, err
		}
		operation = wire.operation()
	}
}

func (builder *NativeBuilder) publishImage(ctx context.Context, verified VerifiedImage) error {
	ref := verified.Image
	group := groupScope(builder.config.Scope, builder.config.Owner)
	read := func() (restImage, error) {
		current, err := builder.compute.cloudImage(ctx, ref)
		if err != nil {
			return current, err
		}
		checked, ok := staged(current, ref.Project, group)
		if !ok || checked.ready.Image != ref || checked.ready.Commit != verified.Commit || checked.ready.BuildKey != verified.BuildKey ||
			current.Labels["pulse-published"] != "" && current.Labels["pulse-published"] != "verified-v1" {
			return current, errors.New("publication identity changed")
		}
		return current, nil
	}
	for tries := 0; tries < 3; tries++ {
		current, err := read()
		if err != nil {
			return err
		}
		if _, ok := published(current, ref.Project, group); ok {
			return nil
		}
		if current.LabelFingerprint == "" {
			return errors.New("image label fingerprint missing")
		}
		labels := maps.Clone(current.Labels)
		labels["pulse-published"] = "verified-v1"
		var wire restOperation
		err = builder.compute.request(ctx, http.MethodPost, builder.compute.endpoint+global(ref.Project, "images", ref.Name)+"/setLabels",
			map[string]any{"labels": labels, "labelFingerprint": current.LabelFingerprint}, &wire)
		var cloudErr *cloudHTTPError
		if errors.As(err, &cloudErr) && cloudErr.status == http.StatusPreconditionFailed {
			continue
		}
		if err == nil {
			_, err = builder.awaitImageOperation(ctx, ref, wire.operation())
		}
		confirmed, readErr := read()
		if readErr == nil && maps.Equal(confirmed.Labels, labels) {
			return nil
		}
		return errors.Join(errors.New("publication labels unconfirmed; no blind replay"), err, readErr)
	}
	return errors.New("image labels continued to change; publication not confirmed")
}
