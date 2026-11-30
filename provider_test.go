package pulsegce

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api "github.com/colony-2/pulse-provider-api"
)

var testScope = Scope{Project: "pulse-test", ProjectNumber: "1234", Zone: "us-central1-a", Subnet: "regions/us-central1/subnetworks/test", GuestAccount: "worker@pulse-test.iam.gserviceaccount.com"}

func openTestStore(test *testing.T, options StoreOptions) *Store {
	test.Helper()
	directory := filepath.Join(test.TempDir(), "private")
	store, err := OpenStore(directory, options)
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(func() { _ = store.Close() })
	return store
}

func fakeImage(profile Profile, commit string) VerifiedImage {
	name := "arm"
	id := "101"
	if profile.Arch == "amd64" {
		name = "amd"
		id = "102"
	}
	return VerifiedImage{Profile: profile, Image: ImageRef{testScope.Project, "prepared-" + name, id}, Ubuntu: ImageRef{"ubuntu-os-cloud", "ubuntu-" + name, "900"}, Commit: commit, Digest: strings.Repeat("1", 64), BuildKey: strings.Repeat("2", 64), CPUMillis: 1750, MemoryBytes: 3 << 30, ScratchBytes: 15 << 30, Tools: map[string]string{"git": "git version test"}, Capabilities: []string{"nix"}, VerifiedAt: time.Unix(100, 0)}
}

func activateTestCatalog(test *testing.T, store *Store) {
	test.Helper()
	catalog := Generation{Project: testScope.Project, Zone: testScope.Zone, Subnet: testScope.Subnet, Selector: "bundled", Commit: BundledCommit}
	for _, profile := range Profiles() {
		catalog.Images = append(catalog.Images, fakeImage(profile, BundledCommit))
	}
	if err := store.activate(context.Background(), catalog); err != nil {
		test.Fatal(err)
	}
}

type fakeCompute struct {
	mu             sync.Mutex
	requests       []InstanceSpec
	insertErr      error
	machine        Machine
	disk           Disk
	deleteRequests []string
	keepDeleting   bool
	preempted      bool
}

func (compute *fakeCompute) Insert(_ context.Context, spec InstanceSpec) (Operation, error) {
	compute.mu.Lock()
	defer compute.mu.Unlock()
	compute.requests = append(compute.requests, spec)
	if compute.insertErr != nil {
		return Operation{}, compute.insertErr
	}
	compute.machine = Machine{ID: "1844674407370955161", Challenge: spec.Attempt.Challenge, BootDisk: spec.Attempt.VM, Status: "RUNNING"}
	compute.disk = Disk{ID: "2001", Challenge: spec.Attempt.Challenge, SourceImageID: spec.Attempt.Image.Image.ID}
	return Operation{Name: "op", TargetID: compute.machine.ID, Done: true}, nil
}
func (compute *fakeCompute) Operation(_ context.Context, _ Scope, _ string) (Operation, error) {
	return Operation{}, errors.New("unmodeled operation")
}
func (compute *fakeCompute) Instance(_ context.Context, _ Scope, _ string) (Machine, error) {
	compute.mu.Lock()
	defer compute.mu.Unlock()
	if compute.machine.ID == "" {
		return Machine{}, ErrResourceNotFound
	}
	return compute.machine, nil
}
func (compute *fakeCompute) Disk(_ context.Context, _ Scope, _ string) (Disk, error) {
	compute.mu.Lock()
	defer compute.mu.Unlock()
	if compute.disk.ID == "" {
		return Disk{}, ErrResourceNotFound
	}
	return compute.disk, nil
}
func (compute *fakeCompute) DeleteInstance(_ context.Context, _ Scope, name string) error {
	compute.mu.Lock()
	defer compute.mu.Unlock()
	compute.deleteRequests = append(compute.deleteRequests, "vm:"+name)
	if !compute.keepDeleting {
		compute.machine = Machine{}
	}
	return nil
}
func (compute *fakeCompute) DeleteDisk(_ context.Context, _ Scope, name string) error {
	compute.mu.Lock()
	defer compute.mu.Unlock()
	compute.deleteRequests = append(compute.deleteRequests, "disk:"+name)
	if !compute.keepDeleting {
		compute.disk = Disk{}
	}
	return nil
}
func (compute *fakeCompute) Preempted(_ context.Context, _ Attempt) (bool, error) {
	return compute.preempted, nil
}

func configForTest() Config {
	return Config{Owner: "owner", Scope: testScope, Capacity: 1, GuestEndpoint: "https://private.example.test:443", Poll: time.Millisecond, Drain: time.Second}
}
func testProvider(test *testing.T, store *Store, compute Compute) *Provider {
	test.Helper()
	provider, err := New(configForTest(), store, compute)
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(provider.Close)
	return provider
}
func jobLaunch(id string) api.Launch {
	return api.Launch{LaunchID: id, Allocation: api.Allocation{Base: "ubuntu*arm64", Capabilities: []string{"nix"}, CPUMillis: 1000}, Job: api.JobRef{JobDB: "http://jobdb.invalid/test", InstanceID: "db", TenantID: "test", JobID: "job"}, Lease: "SENTINEL-do-not-persist-{\"opaque\":true}"}
}
func invokeSubmit(test *testing.T, provider *Provider, launch api.Launch, expected api.Status) {
	test.Helper()
	result, sub, err := provider.Submit(context.Background(), []api.Launch{launch}, api.SubmitOptions{})
	if err != nil || sub != nil || len(result) != 1 || result[0].Status != expected {
		test.Fatalf("submit status %+v, %v", result, err)
	}
}

type driftCompute struct {
	fakeCompute
	unrelated Machine
	spare     Disk
}

func (compute *driftCompute) Insert(ctx context.Context, spec InstanceSpec) (Operation, error) {
	op, err := compute.fakeCompute.Insert(ctx, spec)
	compute.disk.SourceImageID = "999"
	return op, err
}

func (compute *driftCompute) DeleteInstance(ctx context.Context, scope Scope, name string) error {
	if name == "unrelated" {
		compute.unrelated = Machine{}
	}
	return compute.fakeCompute.DeleteInstance(ctx, scope, name)
}

func (compute *driftCompute) DeleteDisk(ctx context.Context, scope Scope, name string) error {
	if name == "unrelated" {
		compute.spare = Disk{}
	}
	return compute.fakeCompute.DeleteDisk(ctx, scope, name)
}

func TestBootImageDriftRefusesLeaseAndCleansOnlyOwnedResources(test *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	store := openTestStore(test, StoreOptions{Now: func() time.Time { return now }})
	activateTestCatalog(test, store)
	compute := &driftCompute{unrelated: Machine{ID: "301"}, spare: Disk{ID: "302"}}
	provider := testProvider(test, store, compute)
	launch := jobLaunch("drift")
	invokeSubmit(test, provider, launch, api.Unavailable)
	attempt, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil || attempt.InstanceID != compute.machine.ID || attempt.Cause != "boot_image_mismatch" || attempt.CompletedAt.IsZero() {
		test.Fatalf("boot drift was not fenced: %+v %v", attempt, err)
	}
	identity := GuestIdentity{testScope.Project, testScope.ProjectNumber, testScope.Zone, compute.machine.ID, testScope.GuestAccount}
	handler := provider.GuestHandler(verifyFunc(func(context.Context, string, string) (GuestIdentity, error) { return identity, nil }))
	response := postGuest(handler, guestAudience(provider.cfg.GuestEndpoint, launch.LaunchID, attempt.Challenge, "lease"), "valid", nil)
	if response.Code != http.StatusGone || bytes.Contains(response.Body.Bytes(), []byte(launch.Lease)) {
		test.Fatal("worker with drifted boot image can still redeem")
	}
	for range 4 {
		if err := provider.Reconcile(ctx); err != nil {
			test.Fatal(err)
		}
		now = now.Add(time.Second)
	}
	cleaned, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil || cleaned.CleanedAt.IsZero() || cleaned.ExitCode != nil || compute.unrelated.ID != "301" || compute.spare.ID != "302" || !reflect.DeepEqual(compute.deleteRequests, []string{"vm:" + attempt.VM, "disk:" + attempt.VM}) {
		test.Fatalf("wrong cleanup result: %+v deletes=%v error=%v", cleaned, compute.deleteRequests, err)
	}
}

type admissionRaceCompute struct {
	fakeCompute
	lookups        atomic.Int32
	checking       chan struct{}
	admissionProof chan string
}

func (compute *admissionRaceCompute) Disk(ctx context.Context, scope Scope, name string) (Disk, error) {
	disk, err := compute.fakeCompute.Disk(ctx, scope, name)
	if compute.lookups.Add(1) == 1 {
		close(compute.checking)
		select {
		case disk.SourceImageID = <-compute.admissionProof:
		case <-ctx.Done():
			return Disk{}, ctx.Err()
		}
	}
	return disk, err
}

func TestLeaseRaceWithConflictingAdmissionEvidence(test *testing.T) {
	for _, scenario := range []struct {
		name           string
		conflicting    bool
		priorAuthority bool
		want           api.Status
	}{
		{"conflicting", true, false, api.Unavailable},
		{"prior-authority-with-conflict", true, true, api.Unknown},
		{"verified", false, false, api.Accepted},
	} {
		test.Run(scenario.name, func(test *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			store := openTestStore(test, StoreOptions{})
			activateTestCatalog(test, store)
			compute := &admissionRaceCompute{checking: make(chan struct{}), admissionProof: make(chan string, 1)}
			provider := testProvider(test, store, compute)
			launch := jobLaunch("race-admission")
			submitted := make(chan []api.Submission, 1)
			go func() {
				rows, _, _ := provider.Submit(ctx, []api.Launch{launch}, api.SubmitOptions{})
				submitted <- rows
			}()
			receive := func() []api.Submission {
				rows := <-submitted
				submitted = nil
				return rows
			}
			defer func() {
				if submitted != nil {
					cancel()
					receive()
				}
			}()
			select {
			case <-compute.checking:
			case <-ctx.Done():
				test.Fatal("submit never reached the boot disk check")
			}
			attempt, err := store.Attempt(ctx, launch.LaunchID)
			if err != nil || attempt.InstanceID == "" || !attempt.AdmittedAt.IsZero() {
				test.Fatalf("expected owned but unadmitted instance: %+v %v", attempt, err)
			}
			identity := GuestIdentity{testScope.Project, testScope.ProjectNumber, testScope.Zone, attempt.InstanceID, testScope.GuestAccount}
			handler := provider.GuestHandler(verifyFunc(func(context.Context, string, string) (GuestIdentity, error) { return identity, nil }))
			leaseURL := guestAudience(provider.cfg.GuestEndpoint, launch.LaunchID, attempt.Challenge, "lease")
			requestLease := func(expected int) {
				response := postGuest(handler, leaseURL, "valid", nil)
				if response.Code != expected || bytes.Contains(response.Body.Bytes(), []byte("SENTINEL")) != (expected == http.StatusOK) {
					test.Fatalf("lease status %d, expected %d", response.Code, expected)
				}
			}
			requestLease(http.StatusConflict)
			if compute.lookups.Load() != 1 {
				test.Fatal("unadmitted worker reached Compute-backed redemption")
			}
			if scenario.priorAuthority {
				if err := store.mutate(ctx, launch.LaunchID, func(current *Attempt) error {
					current.AdmittedAt = store.now().UTC()
					current.DiskID = compute.disk.ID
					return nil
				}); err != nil {
					test.Fatal(err)
				}
				requestLease(http.StatusOK)
			}
			source := attempt.Image.Image.ID
			if scenario.conflicting {
				source = "999"
			}
			compute.admissionProof <- source
			rows := receive()
			if len(rows) != 1 || rows[0].Status != scenario.want {
				test.Fatalf("conflicting admission submit: %+v, want %s", rows, scenario.want)
			}
			if scenario.want == api.Accepted {
				requestLease(http.StatusOK)
			}
			requestLease(http.StatusGone)
			current, err := store.Attempt(ctx, launch.LaunchID)
			declined := scenario.want == api.Unavailable
			if err != nil || current.RedeemedAt.IsZero() != declined || current.AdmittedAt.IsZero() != declined || current.RedeemedAt.Before(current.AdmittedAt) || current.CompletedAt.IsZero() == declined {
				test.Fatalf("inconsistent durable admission or redemption: %+v %v", current, err)
			}
		})
	}
}

func TestCleanupHoldsCapacityOnMissingOrForeignAttachedBootDisk(test *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	store := openTestStore(test, StoreOptions{Now: func() time.Time { return now }})
	activateTestCatalog(test, store)
	compute := &fakeCompute{}
	provider := testProvider(test, store, compute)
	launch := jobLaunch("foreign-attachment")
	invokeSubmit(test, provider, launch, api.Accepted)
	attempt, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil || attempt.DiskID == "" {
		test.Fatalf("wanted pinned boot identity: %+v %v", attempt, err)
	}
	now = attempt.ReadyBy.Add(time.Second)
	foreign := Disk{ID: "8123", Challenge: attempt.Challenge, SourceImageID: attempt.Image.Image.ID}
	for _, observation := range []struct {
		disk  Disk
		issue string
	}{
		{Disk{}, "still reports an attached boot disk"},
		{foreign, "boot disk ownership does not match"},
	} {
		compute.disk = observation.disk
		if err := provider.Reconcile(ctx); err == nil || !strings.Contains(err.Error(), observation.issue) || len(compute.deleteRequests) != 0 {
			test.Fatalf("unresolved attachment is not safe to delete: %v; deletes %v", err, compute.deleteRequests)
		}
		current, err := store.Attempt(ctx, launch.LaunchID)
		if err != nil || !current.CleanedAt.IsZero() || !current.DeletionRequestedAt.IsZero() || !strings.Contains(current.CleanupIssue, observation.issue) || compute.disk != observation.disk {
			test.Fatalf("foreign disk or cleanup fence changed: %+v %v", current, err)
		}
		invokeSubmit(test, provider, jobLaunch("while-attachment-unresolved"), api.NoCapacity)
	}
	compute.machine = Machine{}
	if err := provider.Reconcile(ctx); err == nil || compute.disk != foreign || len(compute.deleteRequests) != 0 {
		test.Fatalf("foreign disk must not be deleted even with VM absent: %v; deletes %v", err, compute.deleteRequests)
	}
	compute.disk = Disk{}
	if err := provider.Reconcile(ctx); err != nil {
		test.Fatal(err)
	}
	now = now.Add(provider.cfg.Drain)
	for range 2 {
		if err := provider.Reconcile(ctx); err != nil {
			test.Fatal(err)
		}
	}
	invokeSubmit(test, provider, jobLaunch("before-absence-confirmed"), api.NoCapacity)
	now = now.Add(provider.cfg.Poll)
	if err := provider.Reconcile(ctx); err != nil {
		test.Fatal(err)
	}
	current, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil || current.CleanedAt.IsZero() || len(compute.deleteRequests) != 0 || len(compute.requests) != 1 {
		test.Fatalf("cleanup did not require confirmed absence: %+v deletes=%v inserts=%d %v", current, compute.deleteRequests, len(compute.requests), err)
	}
}

func TestRESTBootAttachmentUsesFullResourceIdentity(test *testing.T) {
	verifiedAttachment := "https://www.googleapis.com/compute/v1/projects/pulse-test/zones/us-central1-a/disks/worker"
	var attachment atomic.Pointer[string]
	attachment.Store(&verifiedAttachment)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path != "/compute/v1/projects/pulse-test/zones/us-central1-a/instances/worker" {
			test.Errorf("unexpected resource lookup: %v", request.URL.Path)
		}
		_ = json.NewEncoder(writer).Encode(map[string]any{"id": "100", "disks": []any{map[string]any{"boot": true, "autoDelete": true, "source": *attachment.Load()}}})
	}))
	defer server.Close()
	compute, err := NewLoopbackCompute(server.Client(), server.URL+"/compute/v1")
	if err != nil {
		test.Fatal(err)
	}
	machine, err := compute.Instance(context.Background(), testScope, "worker")
	if err != nil || machine.BootDisk != "worker" || machine.OtherAutoDelete {
		test.Fatalf("valid self link did not match: %+v %v", machine, err)
	}
	unrelatedAttachment := strings.Replace(verifiedAttachment, "projects/pulse-test", "projects/unrelated", 1)
	attachment.Store(&unrelatedAttachment)
	machine, err = compute.Instance(context.Background(), testScope, "worker")
	if err != nil || machine.BootDisk != "" || !machine.OtherAutoDelete {
		test.Fatalf("unrelated same-name disk matched: %+v %v", machine, err)
	}
}

type stuckPollCompute struct {
	fakeCompute
	entered, canceled, release chan struct{}
	deadline                   time.Time
}

func (compute *stuckPollCompute) Insert(ctx context.Context, spec InstanceSpec) (Operation, error) {
	op, err := compute.fakeCompute.Insert(ctx, spec)
	op.Done, op.TargetID = false, ""
	return op, err
}

func (compute *stuckPollCompute) Operation(ctx context.Context, _ Scope, _ string) (Operation, error) {
	compute.deadline, _ = ctx.Deadline()
	close(compute.entered)
	<-ctx.Done()
	close(compute.canceled)
	<-compute.release
	return Operation{Name: "late-op", TargetID: "1844674407370955161", Done: true}, nil
}

func TestProvisionDeadlineReconcilesWhileInsertPollIsStuck(test *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var tick atomic.Int64
	base := time.Now().UTC()
	store := openTestStore(test, StoreOptions{Now: func() time.Time { return base.Add(time.Duration(tick.Load())) }})
	activateTestCatalog(test, store)
	compute := &stuckPollCompute{fakeCompute: fakeCompute{keepDeleting: true}, entered: make(chan struct{}), canceled: make(chan struct{}), release: make(chan struct{})}
	cfg := configForTest()
	cfg.ProvisionLimit = 250 * time.Millisecond
	provider, err := New(cfg, store, compute)
	if err != nil {
		test.Fatal(err)
	}
	defer provider.Close()
	launch := jobLaunch("stuck-poll")
	result := make(chan []api.Submission, 1)
	go func() {
		rows, _, _ := provider.Submit(ctx, []api.Launch{launch}, api.SubmitOptions{})
		result <- rows
	}()
	var release sync.Once
	join := func() []api.Submission {
		release.Do(func() { close(compute.release) })
		return <-result
	}
	defer func() {
		if result != nil {
			join()
		}
	}()
	for _, signal := range []chan struct{}{compute.entered, compute.canceled} {
		select {
		case <-signal:
		case <-ctx.Done():
			test.Fatal("operation poll was not canceled by the provisioning deadline")
		}
	}
	attempt, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil || attempt.Operation != "op" || attempt.InstanceID != "" || compute.deadline.Sub(attempt.ReadyBy).Abs() >= cfg.ProvisionLimit {
		test.Fatalf("incorrect stored or effective provisioning deadline: %+v %v %v", attempt, compute.deadline, err)
	}
	if err := provider.Reconcile(ctx); err != nil || len(compute.deleteRequests) != 0 {
		test.Fatalf("deleted before persisted deadline: %v %v", compute.deleteRequests, err)
	}
	tick.Store(int64(cfg.ProvisionLimit))
	if err := provider.Reconcile(ctx); err != nil || !reflect.DeepEqual(compute.deleteRequests, []string{"vm:" + attempt.VM}) {
		test.Fatalf("inflight poll prevented exact VM cleanup: %v %v", compute.deleteRequests, err)
	}
	invokeSubmit(test, provider, launch, api.Unknown)
	invokeSubmit(test, provider, jobLaunch("capacity-while-deleting"), api.NoCapacity)
	compute.keepDeleting = false
	for range 3 {
		if err := provider.Reconcile(ctx); err != nil {
			test.Fatal(err)
		}
	}
	invokeSubmit(test, provider, jobLaunch("capacity-before-confirmation"), api.NoCapacity)
	tick.Add(int64(cfg.Poll))
	if err := provider.Reconcile(ctx); err != nil {
		test.Fatal(err)
	}
	cleaned, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil || cleaned.CleanedAt.IsZero() || len(compute.requests) != 1 {
		test.Fatalf("capacity fence broken: %+v inserts=%d error=%v", cleaned, len(compute.requests), err)
	}
	rows := join()
	result = nil
	after, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil || len(rows) != 1 || rows[0].Status != api.Unknown || !reflect.DeepEqual(cleaned, after) {
		test.Fatalf("late poll overwrote reconciled attempt: %+v %+v %v", rows, after, err)
	}
}

func TestAdmissionRejectsBeforeAnyComputeAndFencesLostInsert(test *testing.T) {
	store := openTestStore(test, StoreOptions{})
	activateTestCatalog(test, store)
	compute := &fakeCompute{insertErr: errors.New("response lost")}
	provider := testProvider(test, store, compute)
	for _, cap := range []int64{1, 30, 2592000, 31536000} {
		launch := jobLaunch(fmt.Sprintf("cap-%d", cap))
		launch.TimeoutSeconds = cap
		invokeSubmit(test, provider, launch, api.Unsupported)
	}
	invalid := jobLaunch("invalid")
	invalid.TimeoutSeconds = 31536001
	invokeSubmit(test, provider, invalid, api.Rejected)
	strict := jobLaunch("strict")
	deadline := time.Now().Add(time.Minute)
	strict.StartBefore = &deadline
	invokeSubmit(test, provider, strict, api.Unsupported)
	oversized := jobLaunch("oversize")
	oversized.MemoryBytes = 1 << 40
	invokeSubmit(test, provider, oversized, api.Unsupported)
	unsupported := jobLaunch("unsupported")
	unsupported.Capabilities = []string{"docker"}
	invokeSubmit(test, provider, unsupported, api.Unsupported)
	if len(compute.requests) != 0 {
		test.Fatalf("unsupported requests touched compute: %d", len(compute.requests))
	}
	launch := jobLaunch("once")
	invokeSubmit(test, provider, launch, api.Unknown)
	invokeSubmit(test, provider, launch, api.Unknown)
	invokeSubmit(test, provider, jobLaunch("limited"), api.NoCapacity)
	if len(compute.requests) != 1 {
		test.Fatalf("insert count %d", len(compute.requests))
	}
	if err := provider.Reconcile(context.Background()); err != nil {
		test.Fatal(err)
	}
	invokeSubmit(test, provider, launch, api.Unknown)
	if len(compute.requests) != 1 {
		test.Fatal("reconciliation retried insert")
	}
}

type verifyFunc func(context.Context, string, string) (GuestIdentity, error)

func (verify verifyFunc) Verify(ctx context.Context, token, audience string) (GuestIdentity, error) {
	return verify(ctx, token, audience)
}

func postGuest(handler http.Handler, target, token string, payload any) *httptest.ResponseRecorder {
	data, _ := json.Marshal(payload)
	request := httptest.NewRequest(http.MethodPost, target, bytes.NewReader(data))
	request.Header.Set("Authorization", "Bearer "+token)
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}

func TestIdentityBoundLeaseAndBinaryTranscriptPersistAfterDeletion(test *testing.T) {
	ctx := context.Background()
	store := openTestStore(test, StoreOptions{})
	activateTestCatalog(test, store)
	compute := &fakeCompute{}
	provider := testProvider(test, store, compute)
	launch := jobLaunch("transcript")
	seen := make(chan api.LaunchLog, 8)
	results, listener, err := provider.Submit(ctx, []api.Launch{launch}, api.SubmitOptions{Listener: &api.ListenOptions{OnLog: func(_ context.Context, entry api.LaunchLog) error { seen <- entry; return nil }}})
	if err != nil || len(results) != 1 || results[0].Status != api.Accepted {
		test.Fatalf("submit %+v %v", results, err)
	}
	attempt, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil {
		test.Fatal(err)
	}
	leaseURL := guestAudience(configForTest().GuestEndpoint, launch.LaunchID, attempt.Challenge, "lease")
	ingestURL := guestAudience(configForTest().GuestEndpoint, launch.LaunchID, attempt.Challenge, "ingest")
	handler := provider.GuestHandler(verifyFunc(func(_ context.Context, token, audience string) (GuestIdentity, error) {
		identity := GuestIdentity{testScope.Project, testScope.ProjectNumber, testScope.Zone, attempt.InstanceID, testScope.GuestAccount}
		switch {
		case token == "other-instance":
			identity.InstanceID = "888"
		case token == "other-project":
			identity.ProjectNumber = "202"
		case token == "other-zone":
			identity.Zone = "us-east1-b"
		case token == "other-account":
			identity.Account = "other@example.com"
		case token == "lease" && audience == leaseURL, token == "append" && audience == ingestURL:
		default:
			return GuestIdentity{}, errors.New("bad signature or audience")
		}
		return identity, nil
	}))
	for _, wrong := range []string{"wrong-signature", "other-instance", "other-project", "other-zone", "other-account", "append"} {
		if result := postGuest(handler, leaseURL, wrong, nil); result.Code == http.StatusOK {
			test.Fatalf("lease delivered to %s", wrong)
		}
	}
	responses := make(chan *httptest.ResponseRecorder, 2)
	for range 2 {
		go func() { responses <- postGuest(handler, leaseURL, "lease", nil) }()
	}
	succeeded := 0
	for range 2 {
		response := <-responses
		if response.Code == http.StatusOK {
			succeeded++
			var lease leaseEnvelope
			if json.NewDecoder(response.Body).Decode(&lease) != nil || lease.Lease != launch.Lease || lease.Job.JobDB != launch.Job.JobDB || lease.Allocation.Base != "ubuntu-26.04-arm64" {
				test.Fatal("lease or verified execution facts changed")
			}
		} else if response.Code != http.StatusGone {
			test.Fatalf("repeat status %d", response.Code)
		}
	}
	if succeeded != 1 {
		test.Fatalf("successful delivery count %d", succeeded)
	}
	now := time.Now().UTC()
	exit := 27
	entries := []GuestRecord{{Sequence: 1, Timestamp: now, Kind: "start"}, {Sequence: 2, Timestamp: now.Add(-time.Second), Kind: "stdout", Data: []byte{'a', 0, 255}}, {Sequence: 3, Timestamp: now, Kind: "stderr", Data: []byte{10, 'e', 254}}, {Sequence: 4, Timestamp: now, Kind: "exit", ExitCode: &exit}}
	if response := postGuest(handler, ingestURL, "lease", entries[0]); response.Code != http.StatusForbidden {
		test.Fatalf("lease token usable for ingest: %d", response.Code)
	}
	for _, entry := range entries {
		for range 2 {
			if response := postGuest(handler, ingestURL, "append", entry); response.Code != http.StatusNoContent {
				test.Fatalf("append %s: %d", entry.Kind, response.Code)
			}
		}
	}
	waitCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	result, err := listener.Wait(waitCtx)
	if err != nil || result.Reason != api.ListenerSourcesClosed {
		test.Fatalf("listener result %+v %v", result, err)
	}
	for range 5 {
		time.Sleep(provider.cfg.Poll)
		if err := provider.Reconcile(ctx); err != nil {
			test.Fatal(err)
		}
	}
	completed, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil || completed.ExitCode == nil || *completed.ExitCode != 27 || completed.CleanedAt.IsZero() {
		test.Fatalf("unconfirmed cleanup or exit %+v %v", completed, err)
	}
	if !reflect.DeepEqual(compute.deleteRequests, []string{"vm:" + attempt.VM, "disk:" + attempt.VM}) {
		test.Fatalf("cleanup order %+v", compute.deleteRequests)
	}
	if err := store.Close(); err != nil {
		test.Fatal(err)
	}
	restarted, err := OpenStore(store.directory, StoreOptions{ReadOnly: true})
	if err != nil {
		test.Fatal(err)
	}
	defer restarted.Close()
	cursor := ""
	records := []LogEntry{}
	for {
		page, entries, _, err := restarted.LogPage(ctx, api.LaunchLogRequest{LaunchID: launch.LaunchID, PageToken: cursor, PageSize: 1})
		if err != nil || page.Incomplete || !page.Finalized {
			test.Fatalf("history %+v %v", page, err)
		}
		records = append(records, entries...)
		cursor = page.NextPageToken
		if !page.HasMore {
			break
		}
	}
	if len(records) != 4 || records[0].WorkerOffset != 0 || records[1].WorkerOffset != 0 || records[2].WorkerOffset != 3 || records[3].WorkerOffset != 6 {
		test.Fatalf("bad raw offsets %+v", records)
	}
	for _, record := range records {
		select {
		case live := <-seen:
			if live.Sequence != record.Sequence || live.Source != record.Source || !live.Timestamp.Equal(record.Timestamp) || !bytes.Equal(live.Data, record.Data) {
				test.Fatal("follow diverged from history")
			}
		default:
			test.Fatal("missing live record")
		}
	}
	if !bytes.Equal(records[1].Data, entries[1].Data) || !bytes.Equal(records[2].Data, entries[2].Data) {
		test.Fatal("worker bytes changed")
	}
	for _, name := range []string{"owner.sqlite", "owner.sqlite-wal", "owner.sqlite-shm"} {
		data, err := os.ReadFile(filepath.Join(store.directory, name))
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			test.Fatal(err)
		}
		if bytes.Contains(data, []byte("SENTINEL-do-not-persist")) {
			test.Fatalf("credential in %s", name)
		}
	}
}

func TestInterruptedUnknownExitAndOwnership(test *testing.T) {
	ctx := context.Background()
	now := time.Now().UTC()
	store := openTestStore(test, StoreOptions{Now: func() time.Time { return now }})
	activateTestCatalog(test, store)
	compute := &fakeCompute{}
	provider := testProvider(test, store, compute)
	launch := jobLaunch("interruption")
	invokeSubmit(test, provider, launch, api.Accepted)
	attempt, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil {
		test.Fatal(err)
	}
	if err := store.mutate(ctx, launch.LaunchID, func(record *Attempt) error { record.RedeemedAt = now; return nil }); err != nil {
		test.Fatal(err)
	}
	for index, kind := range []string{"start", "stdout"} {
		record := GuestRecord{Sequence: uint64(index + 1), Timestamp: now, Kind: kind}
		if kind == "stdout" {
			record.Data = []byte("prefix")
		}
		if err := store.appendGuest(ctx, attempt.LaunchID, record); err != nil {
			test.Fatal(err)
		}
	}
	compute.disk.Challenge = "other-owner"
	compute.machine = Machine{}
	if err := provider.Reconcile(ctx); err == nil || len(compute.deleteRequests) != 0 {
		test.Fatal("reconciliation did not fail closed for unrelated disk")
	}
	compute.disk.Challenge = attempt.Challenge
	if err := provider.Reconcile(ctx); err != nil {
		test.Fatal(err)
	}
	now = now.Add(2 * time.Second)
	for range 4 {
		now = now.Add(provider.cfg.Poll)
		if err := provider.Reconcile(ctx); err != nil {
			test.Fatal(err)
		}
	}
	current, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil || current.ExitCode != nil || current.Cause != "unconfirmed" || current.CleanedAt.IsZero() {
		test.Fatalf("unexpected terminal observations %+v %v", current, err)
	}
	before, err := provider.GetLaunchLog(ctx, api.LaunchLogRequest{LaunchID: attempt.LaunchID})
	if err != nil || !before.Incomplete || !before.Finalized || len(before.Records) != 3 {
		test.Fatalf("missing incomplete transcript %+v %v", before, err)
	}
	compute.preempted = true
	now = now.Add(time.Minute)
	if err := provider.Reconcile(ctx); err != nil {
		test.Fatal(err)
	}
	current, err = store.Attempt(ctx, launch.LaunchID)
	if err != nil || current.Cause != "preempted" {
		test.Fatalf("preemption evidence not recorded: %v %v", current, err)
	}
	after, err := provider.GetLaunchLog(ctx, api.LaunchLogRequest{LaunchID: attempt.LaunchID})
	if err != nil || !reflect.DeepEqual(before, after) {
		test.Fatal("late evidence rewrote transcript")
	}
}

func TestRestartDoesNotRedeemLostAuthority(test *testing.T) {
	ctx := context.Background()
	store := openTestStore(test, StoreOptions{})
	activateTestCatalog(test, store)
	compute := &fakeCompute{}
	original, err := New(configForTest(), store, compute)
	if err != nil {
		test.Fatal(err)
	}
	launch := jobLaunch("restarted")
	invokeSubmit(test, original, launch, api.Accepted)
	original.Close()
	provider := testProvider(test, store, compute)
	attempt, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil {
		test.Fatal(err)
	}
	identity := GuestIdentity{testScope.Project, testScope.ProjectNumber, testScope.Zone, attempt.InstanceID, testScope.GuestAccount}
	if _, err := provider.redeem(ctx, attempt, identity, compute.machine, compute.disk); !errors.Is(err, errTerminal) {
		test.Fatalf("redeemed recovered authority: %v", err)
	}
	if _, err := store.Attempt(ctx, "nonexistent"); !errors.Is(err, sql.ErrNoRows) {
		test.Fatal(err)
	}
}
