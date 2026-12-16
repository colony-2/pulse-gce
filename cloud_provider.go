package pulsegce

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	api "github.com/colony-2/pulse-provider-api"
)

const replyMargin = 250 * time.Millisecond
const maxCloudWork = 16

type CloudConfig struct {
	ImageProject   string
	SerialView     string
	PreemptionView string
}

type cloudImageReader interface {
	cloudImages(context.Context, string) ([]restImage, error)
	cloudImage(context.Context, ImageRef) (restImage, error)
}

type cloudRuntime struct {
	images     cloudImageReader
	inspector  *CloudInspector
	mailboxes  sync.Map
	workMu     sync.Mutex
	activeWork int
	workReady  chan struct{}
}

type cloudSubmission struct {
	mu      sync.Mutex
	ctx     context.Context
	lease   api.Lease
	result  api.Submission
	sealed  bool
	box     *mailbox
	hasWork bool
}

type mailbox struct {
	submission *cloudSubmission
	attempt    Attempt
	ready      bool
	delivered  bool
	receipt    chan struct{}
}

func (submission *cloudSubmission) active() bool {
	return !submission.sealed && requestContextErr(submission.ctx) == nil
}

func (submission *cloudSubmission) setResult(status api.Status, reason string) {
	submission.result.Status, submission.result.Reason = status, reason
}

func (submission *cloudSubmission) record(status api.Status, reason string) {
	submission.mu.Lock()
	defer submission.mu.Unlock()
	if submission.active() && submission.result.Status != api.Accepted {
		submission.setResult(status, reason)
	}
}

func (submission *cloudSubmission) detach(registry *sync.Map) {
	if submission.box != nil {
		registry.Delete(submission.box.attempt.Challenge)
		submission.box = nil
	}
}

func (cloud *cloudRuntime) tryAcquireWork(submission *cloudSubmission) (bool, <-chan struct{}) {
	submission.mu.Lock()
	defer submission.mu.Unlock()
	cloud.workMu.Lock()
	defer cloud.workMu.Unlock()
	if !submission.active() {
		return false, nil
	}
	if cloud.activeWork < maxCloudWork {
		cloud.activeWork++
		submission.hasWork = true
		return true, nil
	}
	if cloud.workReady == nil {
		cloud.workReady = make(chan struct{})
	}
	return false, cloud.workReady
}

func (cloud *cloudRuntime) releaseWorkLocked(submission *cloudSubmission) {
	if !submission.hasWork {
		return
	}
	submission.hasWork = false
	cloud.workMu.Lock()
	defer cloud.workMu.Unlock()
	cloud.activeWork--
	if cloud.workReady != nil {
		close(cloud.workReady)
		cloud.workReady = nil
	}
}

func newCloudProvider(config Config, compute Compute) (*Provider, error) {
	backend, ok := compute.(cloudBackend)
	if !ok || !resourceName.MatchString(config.Cloud.ImageProject) || config.Cloud.ImageProject == config.Scope.Project {
		return nil, errors.New("cloud mode requires an independent image project and a cloud backend")
	}
	inspector, err := newCloudInspector(config.Scope, config.Owner, config.Cloud.SerialView, config.Cloud.PreemptionView, backend)
	if err != nil {
		return nil, err
	}
	cloud := &cloudRuntime{images: backend, inspector: inspector}
	return &Provider{cfg: config, compute: compute, cloud: cloud}, nil
}

func (provider *Provider) cloudCapabilities(ctx context.Context) (api.Capabilities, error) {
	images, err := discoverImages(ctx, provider.cloud.images, provider.cfg.Cloud.ImageProject, groupScope(provider.cfg.Scope, provider.cfg.Owner))
	if err != nil {
		return api.Capabilities{}, err
	}
	result := api.Capabilities{Bases: []api.BaseCapabilities{}, BasesComplete: true}
	for _, image := range images {
		result.Bases = append(result.Bases, api.BaseCapabilities{Name: image.ready.Base, Capabilities: image.ready.Capabilities})
	}
	return result, nil
}

func (provider *Provider) cloudBatch(parent context.Context, launches []api.Launch, options api.SubmitOptions) ([]api.Submission, api.LogSubscription, error) {
	cutoff := time.Now().Add(provider.cfg.ProvisionLimit)
	if deadline, ok := parent.Deadline(); ok && deadline.Add(-replyMargin).Before(cutoff) {
		cutoff = deadline.Add(-replyMargin)
	}
	ctx, cancel := context.WithDeadline(parent, cutoff)
	defer cancel()
	results := make([]api.Submission, len(launches))
	rows := make([]*cloudSubmission, len(launches))
	finished := make(chan struct{}, len(launches))
	pending := 0
	for index, launch := range launches {
		result := api.Submission{LaunchID: launch.LaunchID, Status: api.Unavailable, Reason: "work cutoff before creation"}
		switch {
		case !validLaunch(launch):
			result.Status, result.Reason = api.Rejected, "invalid launch allocation or supplied lease"
		case launch.StartBefore != nil || launch.TimeoutSeconds > 0:
			result.Status, result.Reason = api.Unsupported, "strict start windows and requested infrastructure timeouts are not supported"
		case requestContextErr(ctx) == nil:
			submission := &cloudSubmission{ctx: ctx, lease: launch.Lease, result: result}
			rows[index] = submission
			launch.Lease = ""
			launch.Capabilities = slices.Clone(launch.Capabilities)
			pending++
			go func() {
				provider.cloudSubmit(submission, launch)
				finished <- struct{}{}
			}()
		}
		results[index] = result
	}
waiting:
	for range pending {
		select {
		case <-finished:
		case <-ctx.Done():
			break waiting
		}
	}
	for index, submission := range rows {
		if submission == nil {
			continue
		}
		submission.mu.Lock()
		submission.sealed = true
		submission.lease = ""
		submission.detach(&provider.cloud.mailboxes)
		provider.cloud.releaseWorkLocked(submission)
		results[index] = submission.result
		submission.mu.Unlock()
	}
	if options.Listener == nil {
		return results, nil, nil
	}
	return results, provider.cloudListen(*options.Listener, results), nil
}

func (provider *Provider) cloudSubmit(submission *cloudSubmission, launch api.Launch) {
	ctx := submission.ctx
	for {
		admitted, ready := provider.cloud.tryAcquireWork(submission)
		if admitted {
			break
		}
		if ready == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-ready:
		}
	}
	defer func() {
		submission.mu.Lock()
		defer submission.mu.Unlock()
		provider.cloud.releaseWorkLocked(submission)
	}()
	if requestContextErr(ctx) != nil {
		return
	}
	project := provider.cfg.Cloud.ImageProject
	group := groupScope(provider.cfg.Scope, provider.cfg.Owner)
	images, err := discoverImages(ctx, provider.cloud.images, project, group)
	if err != nil {
		submission.record(api.Unavailable, "cannot discover verified images")
		return
	}
	var selected publishedImage
	for _, image := range images {
		if _, fits := chooseImage(Generation{Images: []VerifiedImage{image.ready}}, launch.Allocation); fits {
			selected = image
			break
		}
	}
	if selected.ready.Image.ID == "" {
		submission.record(api.Unsupported, "no verified fixed profile meets requested constraints")
		return
	}
	for retry := 0; retry < 2; retry++ {
		status, reason, missing := provider.cloudAttempt(submission, launch, selected)
		submission.record(status, reason)
		if !missing || retry != 0 || requestContextErr(ctx) != nil {
			return
		}
		fresh, err := discoverImages(ctx, provider.cloud.images, project, group)
		if err != nil {
			return
		}
		var newer publishedImage
		for _, image := range fresh {
			if image.ready.Arch == selected.ready.Arch && image.compare(selected) > 0 {
				newer = image
				break
			}
		}
		if newer.ready.Image.ID == "" {
			return
		}
		selected = newer
	}
}

func (provider *Provider) cloudAttempt(submission *cloudSubmission, launch api.Launch, selected publishedImage) (api.Status, string, bool) {
	ctx := submission.ctx
	if requestContextErr(ctx) != nil {
		return api.Unavailable, "work cutoff before creation", false
	}
	image := selected.ready
	current, err := provider.cloud.images.cloudImage(ctx, image.Image)
	if requestContextErr(ctx) != nil {
		return api.Unavailable, "work cutoff before creation", false
	}
	if err != nil {
		return api.Unavailable, "selected image unavailable before creation", errors.Is(err, ErrResourceNotFound)
	}
	checked, ok := published(current, image.Image.Project, groupScope(provider.cfg.Scope, provider.cfg.Owner))
	if !ok || !checked.same(selected) {
		return api.Unavailable, "selected image identity changed before creation", false
	}
	requestID, challenge, err := randomFence()
	if err != nil {
		return api.Unavailable, "work cutoff before creation", false
	}
	deadline, _ := ctx.Deadline()
	attempt := Attempt{LaunchID: launch.LaunchID, Job: launch.Job, Owner: provider.cfg.Owner, Scope: provider.cfg.Scope,
		VM: "pulse-w-" + challenge, RequestID: requestID, Challenge: challenge, Image: image, ReadyBy: deadline}
	box := &mailbox{submission: submission, attempt: attempt, receipt: make(chan struct{})}
	submission.mu.Lock()
	if !submission.active() {
		submission.mu.Unlock()
		return api.Unavailable, "work cutoff before creation", false
	}
	submission.setResult(api.Unknown, "worker create response unconfirmed")
	submission.box = box
	provider.cloud.mailboxes.Store(challenge, box)
	submission.mu.Unlock()
	defer func() {
		submission.mu.Lock()
		submission.detach(&provider.cloud.mailboxes)
		submission.mu.Unlock()
	}()
	if requestContextErr(ctx) != nil {
		return api.Unavailable, "work cutoff before creation", false
	}
	operation, err := provider.compute.Insert(ctx, InstanceSpec{Attempt: attempt, Endpoint: provider.cfg.GuestEndpoint, MaxRun: provider.cfg.MaxRun,
		Correlation: launchKey(attempt.Scope, attempt.Owner, launch.LaunchID)})
	if requestContextErr(ctx) != nil {
		return api.Unknown, "worker create response unconfirmed", false
	}
	if err != nil {
		if capacityRejected(err) {
			return api.NoCapacity, "worker capacity unavailable", false
		}
		if definitiveInsertRejection(err) {
			submission.record(api.Unavailable, "worker create rejected")
			if sourceRejected(err, image.Image) && provider.confirmMissing(ctx, attempt) {
				return api.Unavailable, "selected source rejected and absent", true
			}
			return api.Unavailable, "worker create rejected", false
		}
		return api.Unknown, "worker create response unconfirmed", false
	}
	initial := operation
	if !resourceName.MatchString(initial.Name) || !matchesCloudOperation(initial, attempt) {
		return api.Unknown, "worker operation identity unconfirmed", false
	}
	for !operation.Done {
		submission.record(api.Unknown, "worker operation unconfirmed at cutoff")
		if !wait(ctx, provider.cfg.Poll) {
			return api.Unknown, "worker operation unconfirmed at cutoff", false
		}
		operation, err = provider.compute.Operation(ctx, attempt.Scope, initial.Name)
		if err != nil || requestContextErr(ctx) != nil || operation.Name != initial.Name || !matchesCloudOperation(operation, attempt) || initial.TargetID != "" && operation.TargetID != initial.TargetID {
			return api.Unknown, "worker operation lookup unconfirmed", false
		}
	}
	if operation.Failed {
		status, reason := api.Unavailable, "worker operation failed before handoff"
		if operation.Exhausted {
			status, reason = api.NoCapacity, "worker capacity unavailable"
		}
		submission.record(status, reason)
		if cloudLink(operation.SourceMissing, global(image.Image.Project, "images", image.Image.Name)) && provider.confirmMissing(ctx, attempt) {
			return api.Unavailable, "selected source rejected and absent", true
		}
		provider.cleanupFailedCloud(ctx, attempt, operation.TargetID)
		return status, reason, false
	}
	if !numericID.MatchString(operation.TargetID) {
		return api.Unknown, "worker identity unconfirmed", false
	}
	submission.mu.Lock()
	if !submission.active() {
		submission.mu.Unlock()
		return api.Unknown, "worker create response unconfirmed", false
	}
	submission.setResult(api.Unknown, "signed guest receipt unconfirmed at cutoff")
	box.attempt.InstanceID = operation.TargetID
	box.ready = true
	submission.mu.Unlock()
	select {
	case <-box.receipt:
		return api.Accepted, "", false
	case <-ctx.Done():
		select {
		case <-box.receipt:
			return api.Accepted, "", false
		default:
		}
		return api.Unknown, "signed guest receipt unconfirmed at cutoff", false
	}
}

func (provider *Provider) confirmMissing(ctx context.Context, attempt Attempt) bool {
	_, imageErr := provider.cloud.images.cloudImage(ctx, attempt.Image.Image)
	if !errors.Is(imageErr, ErrResourceNotFound) || requestContextErr(ctx) != nil {
		return false
	}
	_, vmErr := provider.compute.Instance(ctx, attempt.Scope, attempt.VM)
	if !errors.Is(vmErr, ErrResourceNotFound) || requestContextErr(ctx) != nil {
		return false
	}
	_, diskErr := provider.compute.Disk(ctx, attempt.Scope, attempt.VM)
	return errors.Is(diskErr, ErrResourceNotFound)
}

func (provider *Provider) cleanupFailedCloud(ctx context.Context, attempt Attempt, targetID string) {
	if !numericID.MatchString(targetID) || requestContextErr(ctx) != nil {
		return
	}
	attempt.InstanceID = targetID
	machine, err := provider.compute.Instance(ctx, attempt.Scope, attempt.VM)
	if err != nil || !ownsMachine(attempt, machine) || machine.OtherAutoDelete || requestContextErr(ctx) != nil {
		return
	}
	disk, err := provider.compute.Disk(ctx, attempt.Scope, attempt.VM)
	if err == nil && verifiedBoot(attempt, machine, disk) && requestContextErr(ctx) == nil {
		_ = provider.compute.DeleteInstance(ctx, attempt.Scope, attempt.VM)
	}
}

func groupScope(scope Scope, owner string) string {
	key := sha256.Sum256([]byte(scope.Project + "\x00" + scope.ProjectNumber + "\x00" + scope.Zone + "\x00" + owner))
	return fmt.Sprintf("%x", key[:16])
}

func launchKey(scope Scope, owner, launch string) string {
	key := sha256.Sum256([]byte(groupScope(scope, owner) + "\x00" + launch))
	return fmt.Sprintf("%x", key[:24])
}
