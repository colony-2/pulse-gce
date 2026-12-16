package pulsegce

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	api "github.com/colony-2/pulse-provider-api"
)

type Scope struct {
	Project       string `json:"project"`
	ProjectNumber string `json:"project_number"`
	Zone          string `json:"zone"`
	Subnet        string `json:"subnet"`
	GuestAccount  string `json:"guest_account"`
}

type InstanceSpec struct {
	Attempt     Attempt
	Endpoint    string
	MaxRun      time.Duration
	Correlation string
}

type Operation struct {
	Name, TargetID                                     string
	TargetLink, Zone, ClientOperationID, SourceMissing string
	Done, Failed, Exhausted                            bool
}

type Machine struct {
	ID, BootDisk, Challenge, Status string
	ObservedAt                      time.Time
	OtherAutoDelete                 bool
}

type Disk struct{ ID, Challenge, SourceImageID string }

var ErrResourceNotFound = errors.New("compute resource not found")
var errDuplicate = errors.New("duplicate launch attempt")

type Compute interface {
	Insert(context.Context, InstanceSpec) (Operation, error)
	Operation(context.Context, Scope, string) (Operation, error)
	Instance(context.Context, Scope, string) (Machine, error)
	Disk(context.Context, Scope, string) (Disk, error)
	DeleteInstance(context.Context, Scope, string) error
	DeleteDisk(context.Context, Scope, string) error
	Preempted(context.Context, Attempt) (bool, error)
}

type Config struct {
	Owner                                             string
	Scope                                             Scope
	Capacity                                          int
	GuestEndpoint                                     string
	ProvisionLimit, CleanupLimit, MaxRun, Drain, Poll time.Duration
	Cloud                                             *CloudConfig
}

type Provider struct {
	cfg       Config
	compute   Compute
	store     *Store
	unlock    func()
	pendingMu sync.Mutex
	pending   map[string]api.Lease
	cleanup   sync.Mutex
	inflight  map[string]struct{}
	cloud     *cloudRuntime
}

var _ api.ProviderWithLaunchLogs = (*Provider)(nil)

func New(config Config, store *Store, compute Compute) (*Provider, error) {
	endpoint, err := url.Parse(config.GuestEndpoint)
	if config.Owner == "" || !resourceName.MatchString(config.Scope.Project) || !resourceName.MatchString(config.Scope.Zone) || config.Scope.Subnet == "" || !numericID.MatchString(config.Scope.ProjectNumber) || !strings.Contains(config.Scope.GuestAccount, "@") || config.Capacity < 0 || err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") || compute == nil {
		return nil, errors.New("owner, project, project number, zone, subnet, guest account, private HTTPS endpoint and valid capacity are required")
	}
	config.GuestEndpoint = strings.TrimSuffix(config.GuestEndpoint, "/")
	for _, entry := range []struct {
		value    *time.Duration
		fallback time.Duration
	}{{&config.ProvisionLimit, 5 * time.Minute}, {&config.CleanupLimit, 5 * time.Minute}, {&config.MaxRun, 10 * time.Minute}, {&config.Drain, 15 * time.Second}, {&config.Poll, 2 * time.Second}} {
		if *entry.value < 0 {
			return nil, errors.New("negative provider safety duration")
		}
		if *entry.value == 0 {
			*entry.value = entry.fallback
		}
	}
	if config.MaxRun < 30*time.Second || config.MaxRun > 24*time.Hour {
		return nil, errors.New("GCE safety timer must be between 30 seconds and 24 hours")
	}
	if config.Cloud != nil {
		return newCloudProvider(config, compute)
	}
	if store == nil {
		return nil, errors.New("legacy serving requires a store")
	}
	unlock, err := store.lock("runtime.lock")
	if err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := store.bindOwner(ctx, config.Owner); err != nil {
		unlock()
		return nil, err
	}
	return &Provider{cfg: config, store: store, compute: compute, unlock: unlock, pending: make(map[string]api.Lease), inflight: make(map[string]struct{})}, nil
}

func (provider *Provider) Close() {
	if provider.unlock != nil {
		provider.unlock()
	}
}
func (provider *Provider) GetCapabilities(ctx context.Context) (api.Capabilities, error) {
	if provider.cloud != nil {
		return provider.cloudCapabilities(ctx)
	}
	catalog, err := provider.store.Catalog(ctx)
	if err != nil {
		return api.Capabilities{}, err
	}
	result := api.Capabilities{Bases: []api.BaseCapabilities{}, BasesComplete: true}
	if !provider.inScope(catalog) {
		return result, nil
	}
	for _, image := range catalog.Images {
		result.Bases = append(result.Bases, api.BaseCapabilities{Name: image.Base, Capabilities: append([]string{}, image.Capabilities...)})
	}
	return result, nil
}

func (provider *Provider) inScope(generation Generation) bool {
	return generation.Project == provider.cfg.Scope.Project && generation.Zone == provider.cfg.Scope.Zone && generation.Subnet == provider.cfg.Scope.Subnet
}

func regexpLaunchID() *regexp.Regexp { return regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`) }

func validLaunch(launch api.Launch) bool {
	if !launchIDPattern.MatchString(launch.LaunchID) || launch.Lease == "" || !utf8.ValidString(string(launch.Lease)) || len(launch.Lease) > 1<<20 || launch.Base == "" || launch.TimeoutSeconds < 0 || launch.TimeoutSeconds > 31536000 || launch.Job.InstanceID == "" || launch.Job.TenantID == "" || launch.Job.JobID == "" {
		return false
	}
	endpoint, err := url.Parse(launch.Job.JobDB)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return false
	}
	for _, quantity := range []int64{launch.CPUMillis, launch.MemoryBytes, launch.ScratchBytes} {
		if quantity < 0 || quantity > api.MaxQuantity {
			return false
		}
	}
	return true
}

func matches(pattern, value string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == value
	}
	if !strings.HasPrefix(value, parts[0]) {
		return false
	}
	value = strings.TrimPrefix(value, parts[0])
	last := parts[len(parts)-1]
	if !strings.HasSuffix(value, last) {
		return false
	}
	value = strings.TrimSuffix(value, last)
	for _, part := range parts[1 : len(parts)-1] {
		_, rest, found := strings.Cut(value, part)
		if !found {
			return false
		}
		value = rest
	}
	return true
}

func chooseImage(generation Generation, allocation api.Allocation) (VerifiedImage, bool) {
	for _, image := range generation.Images {
		if !matches(allocation.Base, image.Base) || allocation.CPUMillis > image.CPUMillis || allocation.MemoryBytes > image.MemoryBytes || allocation.ScratchBytes > image.ScratchBytes {
			continue
		}
		found := true
		for _, need := range allocation.Capabilities {
			if !slices.Contains(image.Capabilities, need) {
				found = false
				break
			}
		}
		if found {
			return image, true
		}
	}
	return VerifiedImage{}, false
}

func randomFence() (string, string, error) {
	var request, nonce [16]byte
	if _, err := rand.Read(request[:]); err != nil {
		return "", "", err
	}
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", "", err
	}
	request[6] = (request[6] & 0x0f) | 0x40
	request[8] = (request[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", request[:4], request[4:6], request[6:8], request[8:10], request[10:]), hex.EncodeToString(nonce[:]), nil
}

func (provider *Provider) Submit(ctx context.Context, launches []api.Launch, options api.SubmitOptions) ([]api.Submission, api.LogSubscription, error) {
	if len(launches) == 0 || len(launches) > api.MaxBatch {
		return nil, nil, errors.New("invalid launch batch length")
	}
	seen := map[string]bool{}
	for _, launch := range launches {
		if seen[launch.LaunchID] {
			return nil, nil, errors.New("duplicate launch ID in batch")
		}
		seen[launch.LaunchID] = true
	}
	if provider.cloud != nil {
		return provider.cloudBatch(ctx, launches, options)
	}
	results := make([]api.Submission, 0, len(launches))
	observed := make([]listenerLaunch, 0, len(launches))
	for _, launch := range launches {
		result, owned := provider.submit(ctx, launch)
		results = append(results, result)
		observed = append(observed, listenerLaunch{id: launch.LaunchID, tracked: owned})
	}
	if options.Listener == nil {
		return results, nil, nil
	}
	return results, provider.subscribe(*options.Listener, observed), nil
}

func (provider *Provider) submit(ctx context.Context, launch api.Launch) (api.Submission, bool) {
	result := func(status api.Status, reason string) api.Submission {
		return api.Submission{LaunchID: launch.LaunchID, Status: status, Reason: reason}
	}
	if !validLaunch(launch) {
		return result(api.Rejected, "invalid launch allocation or supplied lease"), false
	}
	if launch.StartBefore != nil || launch.TimeoutSeconds > 0 {
		return result(api.Unsupported, "strict start windows and requested infrastructure timeouts are not supported"), false
	}
	if ctx.Err() != nil {
		return result(api.Unavailable, "admission canceled before creation"), false
	}
	generation, err := provider.store.Catalog(ctx)
	if err != nil {
		return result(api.Unavailable, "cannot read verified image catalog"), false
	}
	if !provider.inScope(generation) {
		return result(api.Unsupported, "no verified catalog for the configured scope"), false
	}
	image, found := chooseImage(generation, launch.Allocation)
	if !found {
		return result(api.Unsupported, "no verified fixed profile meets requested constraints"), false
	}
	request, challenge, err := randomFence()
	if err != nil {
		return result(api.Unavailable, "cannot create attempt fence"), false
	}
	digest := sha256.Sum256([]byte(provider.cfg.Owner + "\x00" + launch.Job.TenantID + "\x00" + launch.LaunchID + "\x00" + challenge))
	now := provider.store.now().UTC()
	attempt := Attempt{LaunchID: launch.LaunchID, Job: launch.Job, Owner: provider.cfg.Owner, Scope: provider.cfg.Scope, VM: fmt.Sprintf("pulse-%x", digest[:14]), RequestID: request, Challenge: challenge, Image: image, CreatedAt: now, ReadyBy: now.Add(provider.cfg.ProvisionLimit), Status: "starting"}
	provider.pendingMu.Lock()
	allowed, err := provider.store.reserve(ctx, attempt, provider.cfg.Capacity)
	if allowed && err == nil {
		provider.pending[launch.LaunchID] = launch.Lease
		provider.inflight[launch.LaunchID] = struct{}{}
	}
	provider.pendingMu.Unlock()
	if errors.Is(err, errDuplicate) {
		return result(api.Unknown, "this launch has a persisted attempt; refusing to repeat it"), false
	}
	if err != nil {
		return result(api.Unknown, "could not confirm durable admission fence"), false
	}
	if !allowed {
		return result(api.NoCapacity, "combined worker capacity exhausted"), false
	}
	defer func() {
		provider.pendingMu.Lock()
		delete(provider.inflight, launch.LaunchID)
		provider.pendingMu.Unlock()
	}()
	provision, cancel := context.WithTimeout(ctx, attempt.ReadyBy.Sub(provider.store.now()))
	defer cancel()
	if provision.Err() != nil {
		return result(api.Unknown, "provisioning deadline or RPC ended before insert"), true
	}
	operation, err := provider.compute.Insert(provision, InstanceSpec{Attempt: attempt, Endpoint: provider.cfg.GuestEndpoint, MaxRun: provider.cfg.MaxRun})
	if err != nil {
		return result(api.Unknown, "insert result uncertain; reconciling without retry"), true
	}
	if err := provider.storeOperation(provision, attempt, operation); err != nil {
		return result(api.Unknown, "could not commit insert result"), true
	}
	for !operation.Done {
		if operation.Name == "" {
			return result(api.Unknown, "compute did not identify operation"), true
		}
		if !wait(provision, provider.cfg.Poll) {
			return result(api.Unknown, "insert not confirmed before provisioning deadline or RPC end"), true
		}
		operation, err = provider.compute.Operation(provision, attempt.Scope, operation.Name)
		if err != nil {
			return result(api.Unknown, "zonal operation result uncertain"), true
		}
		if err := provider.storeOperation(provision, attempt, operation); err != nil {
			return result(api.Unknown, "could not commit insert result"), true
		}
	}
	if operation.Failed {
		if err := provider.declineAdmission(ctx, attempt.LaunchID, "insert_failed"); err != nil {
			return result(api.Unknown, "could not confirm a definitive decline before handoff"), true
		}
		if operation.Exhausted {
			return result(api.NoCapacity, "Spot capacity unavailable"), true
		}
		return result(api.Unavailable, "compute definitively declined insert"), true
	}
	if !numericID.MatchString(operation.TargetID) {
		return result(api.Unknown, "compute did not report native identity"), true
	}
	attempt.InstanceID = operation.TargetID
	machine, err := provider.compute.Instance(provision, attempt.Scope, attempt.VM)
	if err != nil || !ownsMachine(attempt, machine) || machine.BootDisk != attempt.VM {
		return result(api.Unknown, "cannot confirm the owned instance boot attachment"), true
	}
	disk, err := provider.compute.Disk(provision, attempt.Scope, attempt.VM)
	if err != nil || !ownsDisk(attempt, disk) {
		return result(api.Unknown, "cannot confirm the owned boot disk identity"), true
	}
	if !verifiedBoot(attempt, machine, disk) {
		if err := provider.declineAdmission(ctx, attempt.LaunchID, "boot_image_mismatch"); err != nil {
			return result(api.Unknown, "could not confirm a definitive decline before handoff"), true
		}
		return result(api.Unavailable, "boot disk does not match the activated image"), true
	}
	if err := provider.store.mutate(provision, attempt.LaunchID, func(current *Attempt) error {
		now := provider.store.now().UTC()
		if !current.AdmittedAt.IsZero() || !current.CompletedAt.IsZero() || !now.Before(current.ReadyBy) || !verifiedBoot(*current, machine, disk) {
			return errTerminal
		}
		current.DiskID = disk.ID
		current.AdmittedAt = now
		return nil
	}); err != nil {
		return result(api.Unknown, "could not commit verified boot disk before provisioning ended"), true
	}
	return result(api.Accepted, ""), true
}

func (provider *Provider) declineAdmission(ctx context.Context, launchID, cause string) error {
	persistence, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := provider.store.interruptAttempt(persistence, launchID, cause, false, true); err != nil {
		return err
	}
	provider.forget(launchID)
	return nil
}

func (provider *Provider) storeOperation(ctx context.Context, attempt Attempt, operation Operation) error {
	return provider.store.mutate(ctx, attempt.LaunchID, func(record *Attempt) error {
		if !record.CompletedAt.IsZero() || !provider.store.now().Before(record.ReadyBy) {
			return errTerminal
		}
		if operation.Name != "" {
			record.Operation = operation.Name
		}
		if numericID.MatchString(operation.TargetID) {
			if record.InstanceID != "" && record.InstanceID != operation.TargetID {
				return errors.New("changed operation target")
			}
			record.InstanceID = operation.TargetID
		}
		return nil
	})
}

func (provider *Provider) forget(id string) {
	provider.pendingMu.Lock()
	delete(provider.pending, id)
	provider.pendingMu.Unlock()
}

func (provider *Provider) GetLaunchLog(ctx context.Context, request api.LaunchLogRequest) (api.LaunchLogResponse, error) {
	if provider.cloud != nil {
		return provider.cloud.inspector.GetLaunchLog(ctx, request)
	}
	result, _, _, err := provider.store.LogPage(ctx, request)
	return result, err
}

func (provider *Provider) List(ctx context.Context, request api.ListRequest) (api.ListResponse, error) {
	if request.PageSize < 0 || request.PageSize > 100 || len(request.PageToken) > 16384 || request.LaunchID != "" && !launchIDPattern.MatchString(request.LaunchID) {
		return api.ListResponse{}, errors.New("invalid list request")
	}
	if provider.cloud != nil {
		return provider.cloud.inspector.List(ctx, request)
	}
	attempts, err := provider.store.Attempts(ctx, true)
	if err != nil {
		return api.ListResponse{}, err
	}
	slices.SortFunc(attempts, func(a, b Attempt) int { return strings.Compare(a.LaunchID, b.LaunchID) })
	size := request.PageSize
	if size == 0 {
		size = 100
	}
	var after string
	if request.PageToken != "" {
		prefix := token(provider.store.directory, request.LaunchID, 1) + ":"
		if !strings.HasPrefix(request.PageToken, prefix) {
			return api.ListResponse{}, errors.New("invalid instance page token")
		}
		after = strings.TrimPrefix(request.PageToken, prefix)
		if !launchIDPattern.MatchString(after) {
			return api.ListResponse{}, errors.New("invalid instance page token")
		}
	}
	response := api.ListResponse{Items: []api.Instance{}}
	for _, attempt := range attempts {
		if attempt.Owner != provider.cfg.Owner || attempt.LaunchID <= after || request.LaunchID != "" && attempt.LaunchID != request.LaunchID {
			continue
		}
		machine, err := provider.compute.Instance(ctx, attempt.Scope, attempt.VM)
		if errors.Is(err, ErrResourceNotFound) {
			continue
		}
		if err != nil {
			return api.ListResponse{}, err
		}
		if !ownsMachine(attempt, machine) {
			continue
		}
		if len(response.Items) == size {
			response.NextPageToken = token(provider.store.directory, request.LaunchID, 1) + ":" + response.Items[size-1].LaunchID
			break
		}
		state := "starting"
		switch machine.Status {
		case "RUNNING":
			state = "running"
		case "STOPPING", "TERMINATED":
			state = "stopping"
		case "SUSPENDED":
			state = "paused"
		}
		entry := api.Instance{ID: machine.ID, LaunchID: attempt.LaunchID, Job: attempt.Job, State: state, Refs: []string{attempt.VM}, CreatedAt: &attempt.CreatedAt}
		if !attempt.StartedAt.IsZero() {
			entry.StartedAt = &attempt.StartedAt
		}
		response.Items = append(response.Items, entry)
	}
	return response, nil
}

func ownsMachine(attempt Attempt, machine Machine) bool {
	return numericID.MatchString(machine.ID) && machine.Challenge == attempt.Challenge && (attempt.InstanceID == "" || attempt.InstanceID == machine.ID)
}
func ownsDisk(attempt Attempt, disk Disk) bool {
	return numericID.MatchString(disk.ID) && disk.Challenge == attempt.Challenge && (attempt.DiskID == "" || disk.ID == attempt.DiskID)
}

func verifiedBoot(attempt Attempt, machine Machine, disk Disk) bool {
	return ownsMachine(attempt, machine) && machine.BootDisk == attempt.VM && ownsDisk(attempt, disk) && disk.SourceImageID == attempt.Image.Image.ID
}

func (provider *Provider) Reconcile(ctx context.Context) error {
	if provider.cloud != nil {
		return nil
	}
	provider.cleanup.Lock()
	defer provider.cleanup.Unlock()
	if err := provider.store.Sweep(ctx); err != nil {
		return err
	}
	attempts, err := provider.store.Attempts(ctx, false)
	if err != nil {
		return err
	}
	var errorsFound []error
	for _, attempt := range attempts {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if attempt.Owner != provider.cfg.Owner {
			continue
		}
		if err := provider.reconcile(ctx, attempt); err != nil {
			errorsFound = append(errorsFound, fmt.Errorf("launch %s: %w", attempt.LaunchID, err))
		}
	}
	return errors.Join(errorsFound...)
}

func (provider *Provider) reconcile(ctx context.Context, attempt Attempt) error {
	if !attempt.CleanedAt.IsZero() {
		if attempt.ExitCode != nil || attempt.Cause == "preempted" || attempt.InstanceID == "" || attempt.Cause != "unconfirmed" || provider.store.now().Sub(attempt.CompletedAt) > DefaultLogAge || provider.store.now().Sub(attempt.LastEvidenceCheck) < time.Minute {
			return nil
		}
		if err := provider.store.mutate(ctx, attempt.LaunchID, func(current *Attempt) error { current.LastEvidenceCheck = provider.store.now().UTC(); return nil }); err != nil {
			return err
		}
		if confirmed, err := provider.compute.Preempted(ctx, attempt); err != nil {
			return err
		} else if confirmed {
			return provider.store.mutate(ctx, attempt.LaunchID, func(current *Attempt) error { current.Cause = "preempted"; return nil })
		}
		return nil
	}
	provider.pendingMu.Lock()
	_, inflight := provider.inflight[attempt.LaunchID]
	_, pending := provider.pending[attempt.LaunchID]
	provider.pendingMu.Unlock()
	now := provider.store.now().UTC()
	if inflight && now.Before(attempt.ReadyBy) {
		return nil
	}
	machine, lookupErr := provider.compute.Instance(ctx, attempt.Scope, attempt.VM)
	exists := lookupErr == nil
	if lookupErr != nil && !errors.Is(lookupErr, ErrResourceNotFound) {
		return lookupErr
	}
	if exists && !ownsMachine(attempt, machine) {
		return provider.issue(ctx, attempt, "instance ownership does not match; operator reconciliation required")
	}
	disk, diskErr := provider.compute.Disk(ctx, attempt.Scope, attempt.VM)
	diskExists := diskErr == nil
	if diskErr != nil && !errors.Is(diskErr, ErrResourceNotFound) {
		return diskErr
	}
	if diskExists && !ownsDisk(attempt, disk) {
		return provider.issue(ctx, attempt, "boot disk ownership does not match; operator reconciliation required")
	}
	if exists && (machine.OtherAutoDelete || machine.BootDisk != attempt.VM) {
		return provider.issue(ctx, attempt, "instance attachments do not match; operator reconciliation required")
	}
	if exists && !diskExists {
		return provider.issue(ctx, attempt, "instance still reports an attached boot disk but its ownership cannot be confirmed")
	}
	if exists || diskExists {
		err := provider.store.mutate(ctx, attempt.LaunchID, func(current *Attempt) error {
			current.AbsentSince = time.Time{}
			if exists {
				if !ownsMachine(*current, machine) {
					return errors.New("instance identity changed")
				}
				current.InstanceID = machine.ID
			}
			if diskExists {
				if !ownsDisk(*current, disk) {
					return errors.New("disk identity changed")
				}
				current.DiskID = disk.ID
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if exists && diskExists && now.Before(attempt.ReadyBy) && attempt.CompletedAt.IsZero() && (pending || !attempt.RedeemedAt.IsZero()) && (machine.Status != "STOPPING" && machine.Status != "TERMINATED") {
		return nil
	}
	if exists && !attempt.StartedAt.IsZero() && now.Before(attempt.ReadyBy.Add(provider.cfg.MaxRun+time.Minute)) && attempt.CompletedAt.IsZero() && (machine.Status != "STOPPING" && machine.Status != "TERMINATED") {
		return nil
	}
	if !exists && attempt.InstanceID == "" && !diskExists {
		if now.Before(attempt.ReadyBy) && (pending || !attempt.RedeemedAt.IsZero()) {
			return nil
		}
		if attempt.Operation != "" {
			operation, err := provider.compute.Operation(ctx, attempt.Scope, attempt.Operation)
			if err == nil && operation.Done && operation.Failed {
				provider.forget(attempt.LaunchID)
				return provider.store.interrupt(ctx, attempt.LaunchID, "insert_failed", true)
			}
		}
		provider.forget(attempt.LaunchID)
		return provider.issue(ctx, attempt, "insert outcome unresolved; no replacement or release of capacity")
	}
	if attempt.CompletedAt.IsZero() {
		if !exists || machine.Status == "STOPPING" || machine.Status == "TERMINATED" {
			if attempt.MissingAt.IsZero() {
				return provider.store.mutate(ctx, attempt.LaunchID, func(current *Attempt) error { current.MissingAt = now; return nil })
			}
			if now.Sub(attempt.MissingAt) < provider.cfg.Drain {
				return nil
			}
		}
		cause := "unconfirmed"
		if exists && machine.Status != "TERMINATED" && machine.Status != "STOPPING" {
			cause = "bootstrap_deadline"
		}
		if err := provider.store.interrupt(ctx, attempt.LaunchID, cause, false); err != nil {
			return err
		}
	}
	provider.forget(attempt.LaunchID)
	if attempt.DeletionRequestedAt.IsZero() {
		if err := provider.store.mutate(ctx, attempt.LaunchID, func(current *Attempt) error { current.DeletionRequestedAt = now; return nil }); err != nil {
			return err
		}
	} else if now.Sub(attempt.DeletionRequestedAt) > provider.cfg.CleanupLimit {
		if err := provider.store.mutate(ctx, attempt.LaunchID, func(current *Attempt) error {
			current.CleanupIssue = "cleanup deadline exceeded; resources not confirmed absent"
			return nil
		}); err != nil {
			return err
		}
	}
	if exists {
		return ignoreMissing(provider.compute.DeleteInstance(ctx, attempt.Scope, attempt.VM))
	}
	if diskExists {
		return ignoreMissing(provider.compute.DeleteDisk(ctx, attempt.Scope, attempt.VM))
	}
	if attempt.InstanceID == "" || attempt.DeletionRequestedAt.IsZero() {
		return nil
	}
	if attempt.AbsentSince.IsZero() {
		return provider.store.mutate(ctx, attempt.LaunchID, func(current *Attempt) error { current.AbsentSince = now; return nil })
	}
	if now.Sub(attempt.AbsentSince) < provider.cfg.Poll {
		return nil
	}
	return provider.store.interrupt(ctx, attempt.LaunchID, "unconfirmed", true)
}

func (provider *Provider) issue(ctx context.Context, attempt Attempt, message string) error {
	if err := provider.store.mutate(ctx, attempt.LaunchID, func(current *Attempt) error {
		current.CleanupIssue = message
		current.AbsentSince = time.Time{}
		return nil
	}); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return err
	}
	return errors.New(message)
}

func ignoreMissing(err error) error {
	if errors.Is(err, ErrResourceNotFound) {
		return nil
	}
	return err
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
