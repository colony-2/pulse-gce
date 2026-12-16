package pulsegce

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
)

const imageContract = "ubuntu2604-v1"

var noncePattern = regexp.MustCompile(`^[0-9a-f]{32}$`)
var imageNamePattern = regexp.MustCompile(`^pulse-i-(arm64|amd64)-([0-9a-z]{1,13})-([0-9a-f]{32})$`)

type publishedImage struct {
	ready      VerifiedImage
	created    time.Time
	numeric    uint64
	sourceDisk string
}

func (image publishedImage) compare(other publishedImage) int {
	if order := image.created.Compare(other.created); order != 0 {
		return order
	}
	return cmp.Compare(image.numeric, other.numeric)
}

func (image publishedImage) same(other publishedImage) bool {
	return image.ready.Image == other.ready.Image && image.compare(other) == 0 && image.sourceDisk == other.sourceDisk && image.ready.Commit == other.ready.Commit && image.ready.BuildKey == other.ready.BuildKey
}

func cloudProfile(profile Profile) VerifiedImage {
	return VerifiedImage{Profile: profile, CPUMillis: 1700, MemoryBytes: 1 << 30, ScratchBytes: 20 << 30, Capabilities: []string{}}
}

func staged(image restImage, project, group string) (publishedImage, bool) {
	parts := imageNamePattern.FindStringSubmatch(image.Name)
	if parts == nil || !cloudLink(image.SelfLink, global(project, "images", image.Name)) || image.Status != "READY" || image.Deprecated != nil ||
		image.Labels[attemptLabel] != parts[3] || image.Labels["pulse-scope"] != group || image.Labels["pulse-contract"] != imageContract || !commitPattern.MatchString(image.Labels["pulse-commit"]) ||
		!noncePattern.MatchString(image.Labels["pulse-build-a"]) || !noncePattern.MatchString(image.Labels["pulse-build-b"]) {
		return publishedImage{}, false
	}
	disk, diskErr := strconv.ParseUint(image.SourceDiskID, 10, 64)
	id, idErr := strconv.ParseUint(image.ID, 10, 64)
	created, timeErr := time.Parse(time.RFC3339Nano, image.CreationTimestamp)
	if diskErr != nil || idErr != nil || timeErr != nil || disk == 0 || id == 0 || strconv.FormatUint(disk, 36) != parts[2] || !numericID.MatchString(image.ID) {
		return publishedImage{}, false
	}
	for _, profile := range Profiles() {
		if profile.Arch == parts[1] && archMatches(profile.Arch, image.Architecture) {
			ready := cloudProfile(profile)
			ready.Image = ImageRef{Project: project, Name: image.Name, ID: image.ID}
			ready.Commit = image.Labels["pulse-commit"]
			ready.BuildKey = image.Labels["pulse-build-a"] + image.Labels["pulse-build-b"]
			return publishedImage{ready: ready, created: created, numeric: id, sourceDisk: image.SourceDiskID}, true
		}
	}
	return publishedImage{}, false
}

func published(image restImage, project, group string) (publishedImage, bool) {
	if image.Labels["pulse-published"] != "verified-v1" {
		return publishedImage{}, false
	}
	return staged(image, project, group)
}

func pageURL(path, token string) string {
	if token == "" {
		return path
	}
	return path + "?" + url.Values{"pageToken": {token}}.Encode()
}

func readPages[Item any](ctx context.Context, read func(context.Context, string) ([]Item, string, error)) ([]Item, error) {
	items := []Item{}
	seen := map[string]bool{}
	for token := ""; !seen[token] && len(seen) < 1000; {
		seen[token] = true
		page, next, err := read(ctx, token)
		if err != nil {
			return nil, err
		}
		items = append(items, page...)
		if next == "" {
			return items, nil
		}
		token = next
	}
	return nil, errors.New("cloud listing did not finish")
}

func (compute *RESTCompute) cloudImages(ctx context.Context, project string) ([]restImage, error) {
	return readPages(ctx, func(ctx context.Context, token string) ([]restImage, string, error) {
		var page struct {
			Items         []restImage
			NextPageToken string
		}
		path := strings.TrimSuffix(global(project, "images", ""), "/")
		err := compute.request(ctx, http.MethodGet, pageURL(compute.endpoint+path, token), nil, &page)
		return page.Items, page.NextPageToken, err
	})
}

func (compute *RESTCompute) cloudImage(ctx context.Context, ref ImageRef) (restImage, error) {
	var image restImage
	err := compute.request(ctx, http.MethodGet, compute.endpoint+global(ref.Project, "images", ref.Name), nil, &image)
	return image, err
}

func eligibleImages(ctx context.Context, reader cloudImageReader, project, group string) ([]publishedImage, error) {
	all, err := reader.cloudImages(ctx, project)
	if err != nil {
		return nil, err
	}
	images := []publishedImage{}
	names, ids := map[string]restImage{}, map[string]string{}
	for _, candidate := range all {
		if prior, ok := names[candidate.Name]; ok {
			if prior.ID != candidate.ID || prior.CreationTimestamp != candidate.CreationTimestamp || prior.SourceDiskID != candidate.SourceDiskID || prior.SelfLink != candidate.SelfLink ||
				prior.Status != candidate.Status || prior.Architecture != candidate.Architecture || (prior.Deprecated == nil) != (candidate.Deprecated == nil) || !maps.Equal(prior.Labels, candidate.Labels) {
				return nil, errors.New("conflicting image identity in inventory")
			}
			continue
		}
		names[candidate.Name] = candidate
		image, ok := published(candidate, project, group)
		if !ok {
			continue
		}
		if name, exists := ids[candidate.ID]; exists && name != candidate.Name {
			return nil, errors.New("conflicting numeric image identity")
		}
		ids[candidate.ID] = candidate.Name
		images = append(images, image)
	}
	slices.SortFunc(images, func(first, second publishedImage) int { return second.compare(first) })
	return images, nil
}

func discoverImages(ctx context.Context, reader cloudImageReader, project, group string) ([]publishedImage, error) {
	images, err := eligibleImages(ctx, reader, project, group)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	return slices.DeleteFunc(images, func(image publishedImage) bool {
		previouslySeen := seen[image.ready.Arch]
		seen[image.ready.Arch] = true
		return previouslySeen
	}), nil
}

func (compute *RESTCompute) DiscoverImages(ctx context.Context, project string, scope Scope, owner string) ([]VerifiedImage, error) {
	if !resourceName.MatchString(project) || project == scope.Project || !validInspectionScope(scope, owner) {
		return nil, errors.New("invalid image discovery scope")
	}
	images, err := discoverImages(ctx, compute, project, groupScope(scope, owner))
	result := make([]VerifiedImage, 0, len(images))
	for _, image := range images {
		result = append(result, image.ready)
	}
	return result, err
}

type ImageCleanupResult struct {
	Image, Witness ImageRef
	Status         string
}

type ImageDeletionApproval struct {
	TargetProject, TargetProjectNumber, Namespace, PublisherReview string
	RehearsalProject, RehearsalProjectNumber, RehearsalReview      string
}

func (approval ImageDeletionApproval) valid(project string) bool {
	return approval.TargetProject == project && numericID.MatchString(approval.TargetProjectNumber) && approval.Namespace == "pulse-i" &&
		resourceName.MatchString(approval.RehearsalProject) && approval.RehearsalProject != project && numericID.MatchString(approval.RehearsalProjectNumber) &&
		approval.RehearsalProjectNumber != approval.TargetProjectNumber && strings.TrimSpace(approval.PublisherReview) != "" && strings.TrimSpace(approval.RehearsalReview) != "" &&
		approval.PublisherReview != approval.RehearsalReview
}

func (compute *RESTCompute) CleanImages(ctx context.Context, project string, scope Scope, owner string, apply bool, approval ImageDeletionApproval) ([]ImageCleanupResult, error) {
	if !resourceName.MatchString(project) || project == scope.Project || !validInspectionScope(scope, owner) {
		return nil, errors.New("invalid image cleanup scope")
	}
	if apply && !approval.valid(project) {
		return nil, errors.New("apply requires target publisher sign-off and a separate final-role deletion rehearsal")
	}
	group := groupScope(scope, owner)
	images, err := eligibleImages(ctx, compute, project, group)
	if err != nil {
		return nil, err
	}
	newest := map[string]publishedImage{}
	results := []ImageCleanupResult{}
	for _, image := range images {
		witness, found := newest[image.ready.Arch]
		if !found {
			newest[image.ready.Arch] = image
			continue
		}
		result := ImageCleanupResult{Image: image.ready.Image, Witness: witness.ready.Image, Status: "preview"}
		if apply {
			result.Status, err = compute.deleteOlder(ctx, project, group, image, witness)
		}
		results = append(results, result)
		if err != nil {
			return results, err
		}
	}
	return results, nil
}

func (compute *RESTCompute) deleteOlder(ctx context.Context, project, group string, candidate, witness publishedImage) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	for _, listed := range []publishedImage{witness, candidate} {
		current, err := compute.cloudImage(ctx, listed.ready.Image)
		if err != nil {
			return "skipped: exact image unavailable", nil
		}
		if current.ID != listed.ready.Image.ID {
			return "scope breach", errors.New("image name returned an unexpected ID; stopped cleanup")
		}
		checked, ok := published(current, project, group)
		if !ok || !checked.same(listed) {
			return "skipped: image provenance changed", nil
		}
	}
	path := compute.endpoint + global(project, "images", candidate.ready.Image.Name)
	var wire restOperation
	err := compute.request(ctx, http.MethodDelete, path, nil, &wire)
	if err == nil {
		for {
			if wire.TargetID != "" && wire.TargetID != candidate.ready.Image.ID || wire.TargetLink != "" && !cloudLink(wire.TargetLink, global(project, "images", candidate.ready.Image.Name)) {
				return "scope breach", errors.New("delete operation identified a different image; stopped cleanup")
			}
			if wire.Status == "DONE" || !resourceName.MatchString(wire.Name) || !wait(ctx, time.Second) {
				break
			}
			name := wire.Name
			if err := compute.request(ctx, http.MethodGet, compute.endpoint+global(project, "operations", name), nil, &wire); err != nil || wire.Name != name {
				break
			}
		}
	}
	current, err := compute.cloudImage(ctx, candidate.ready.Image)
	if errors.Is(err, ErrResourceNotFound) {
		return "absent", nil
	}
	if err == nil && current.ID != candidate.ready.Image.ID {
		return "scope breach", errors.New("image name was reused; stopped cleanup")
	}
	return "unresolved", fmt.Errorf("deletion not confirmed for %s; no replay", candidate.ready.Image.Name)
}
