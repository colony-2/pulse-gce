package pulsegce

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	api "github.com/colony-2/pulse-provider-api"
)

type flociFixtures struct {
	testing                   *testing.T
	transport                 http.RoundTripper
	machineType, fixtureImage string
	originalPosts             int
}

func (fixture *flociFixtures) RoundTrip(request *http.Request) (*http.Response, error) {
	if request.Method == http.MethodPost && strings.HasSuffix(request.URL.Path, "/instances") {
		var body map[string]any
		raw, err := io.ReadAll(request.Body)
		_ = request.Body.Close()
		if err != nil {
			return nil, err
		}
		if err := json.Unmarshal(raw, &body); err != nil {
			return nil, err
		}
		disks := body["disks"].([]any)
		boot := disks[0].(map[string]any)
		params := boot["initializeParams"].(map[string]any)
		scheduling := body["scheduling"].(map[string]any)
		nic := body["networkInterfaces"].([]any)[0].(map[string]any)
		if body["machineType"] != "zones/us-central1-a/machineTypes/n4d-highcpu-2" || params["sourceImage"] != "projects/pulse-test/global/images/prepared-amd" || !strings.HasSuffix(params["diskType"].(string), "/hyperdisk-balanced") || params["diskSizeGb"] != "30" || boot["autoDelete"] != true || nic["nicType"] != "GVNIC" || nic["subnetwork"] != testScope.Subnet || nic["accessConfigs"] != nil || scheduling["provisioningModel"] != "SPOT" || scheduling["instanceTerminationAction"] != "DELETE" || scheduling["automaticRestart"] != false || scheduling["maxRunDuration"].(map[string]any)["seconds"] != "600" || request.URL.Query().Get("requestId") == "" {
			fixture.testing.Errorf("unexpected production request: %s", raw)
		}
		if bytes.Contains(raw, []byte("SENTINEL-do-not-persist")) {
			fixture.testing.Error("lease escaped into Compute input")
		}
		fixture.originalPosts++
		body["machineType"] = fixture.machineType
		params["sourceImage"] = fixture.fixtureImage
		params["diskType"] = "zones/us-central1-a/diskTypes/pd-balanced"
		raw, err = json.Marshal(body)
		if err != nil {
			return nil, err
		}
		request = request.Clone(request.Context())
		request.Body = io.NopCloser(bytes.NewReader(raw))
		request.ContentLength = int64(len(raw))
	}
	response, err := fixture.transport.RoundTrip(request)
	if err == nil && response.StatusCode >= 400 && response.StatusCode != 404 {
		raw, readErr := io.ReadAll(response.Body)
		_ = response.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		fixture.testing.Logf("emulator HTTP %s: %s", response.Status, raw)
		response.Body = io.NopCloser(bytes.NewReader(raw))
	}
	return response, err
}

func TestFlociComputeLifecycle(test *testing.T) {
	endpoint := os.Getenv("PULSE_GCE_FLOCI_ENDPOINT")
	if endpoint == "" {
		test.Skip("set PULSE_GCE_FLOCI_ENDPOINT with the pinned Floci runner")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 25*time.Second)
	defer cancel()
	fixture := &flociFixtures{testing: test, transport: http.DefaultTransport, machineType: "zones/us-central1-a/machineTypes/n2d-standard-2", fixtureImage: "projects/ubuntu-os-cloud/global/images/ubuntu-2404-noble-amd64-v20261001"}
	compute, err := NewLoopbackCompute(&http.Client{Transport: fixture}, endpoint)
	if err != nil {
		test.Fatal(err)
	}
	nonce, _, err := randomFence()
	if err != nil {
		test.Fatal(err)
	}
	scope := testScope
	scope.Subnet = "projects/pulse-test/regions/us-central1/subnetworks/pulse-" + nonce[:8]
	network := "pulse-" + nonce[:8]
	var op restOperation
	body := map[string]any{"name": network, "autoCreateSubnetworks": false}
	if err := compute.request(ctx, http.MethodPost, compute.endpoint+"/projects/pulse-test/global/networks", body, &op); err != nil {
		test.Fatal(err)
	}
	defer func() {
		_ = compute.request(ctx, http.MethodDelete, compute.endpoint+global(scope.Project, "networks", network), nil, nil)
	}()
	body = map[string]any{"name": network, "network": "projects/pulse-test/global/networks/" + network, "ipCidrRange": "10.93.1.0/24"}
	if err := compute.request(ctx, http.MethodPost, compute.endpoint+"/projects/pulse-test/regions/us-central1/subnetworks", body, &op); err != nil {
		test.Fatal(err)
	}
	defer func() { _ = compute.request(ctx, http.MethodDelete, compute.endpoint+"/"+scope.Subnet, nil, nil) }()
	// Wait for the regional subnet fixture before launching. The request capture
	// below intentionally asserts the production subnet too.
	for {
		if err := compute.request(ctx, http.MethodGet, compute.endpoint+"/"+scope.Subnet, nil, nil); err == nil {
			break
		}
		if !wait(ctx, 25*time.Millisecond) {
			test.Fatal(ctx.Err())
		}
	}
	previousScope := testScope
	testScope = scope
	defer func() { testScope = previousScope }()
	store := openTestStore(test, StoreOptions{})
	activateTestCatalog(test, store)
	test.Run("bake-control-plane", func(test *testing.T) { exerciseFlociBake(test, ctx, endpoint, scope, store) })
	catalog, err := store.Catalog(ctx)
	if err != nil {
		test.Fatal(err)
	}
	// Floci lacks the production base families in its static catalog. Substitute
	// only its native fixture ID so the real disk-provenance checks still run.
	catalog.Images[1].Image.ID = "976970056"
	if err := store.activate(ctx, catalog); err != nil {
		test.Fatal(err)
	}
	cfg := configForTest()
	cfg.Scope = scope
	cfg.Poll = 20 * time.Millisecond
	provider, err := New(cfg, store, compute)
	if err != nil {
		test.Fatal(err)
	}
	defer provider.Close()
	launch := jobLaunch("floci-amd64")
	launch.Base = "ubuntu-26.04-amd64"
	results, _, err := provider.Submit(ctx, []api.Launch{launch}, api.SubmitOptions{})
	if err != nil || len(results) != 1 || results[0].Status != api.Accepted {
		test.Fatalf("emulated insert: %+v %v", results, err)
	}
	attempt, err := store.Attempt(ctx, launch.LaunchID)
	if err != nil {
		test.Fatal(err)
	}
	if fixture.originalPosts != 1 {
		test.Fatalf("production insert count %d", fixture.originalPosts)
	}
	machine, err := compute.Instance(ctx, scope, attempt.VM)
	if err != nil || !ownsMachine(attempt, machine) || machine.BootDisk != attempt.VM {
		test.Fatalf("instance identity %+v %v", machine, err)
	}
	disk, err := compute.Disk(ctx, scope, attempt.VM)
	if err != nil || !ownsDisk(attempt, disk) {
		test.Fatalf("disk identity %+v %v", disk, err)
	}
	active, err := provider.List(ctx, api.ListRequest{})
	if err != nil || len(active.Items) != 1 || active.Items[0].ID != machine.ID {
		test.Fatalf("active list %+v %v", active, err)
	}
	if err := store.interrupt(ctx, attempt.LaunchID, "test_cleanup", false); err != nil {
		test.Fatal(err)
	}
	for {
		if err := provider.Reconcile(ctx); err != nil {
			test.Fatal(err)
		}
		current, err := store.Attempt(ctx, attempt.LaunchID)
		if err != nil {
			test.Fatal(err)
		}
		if !current.CleanedAt.IsZero() {
			break
		}
		if !wait(ctx, 25*time.Millisecond) {
			test.Fatal(ctx.Err())
		}
	}
	if _, err := compute.Instance(ctx, scope, attempt.VM); !errors.Is(err, ErrResourceNotFound) {
		test.Fatalf("VM remained: %v", err)
	}
	if _, err := compute.Disk(ctx, scope, attempt.VM); !errors.Is(err, ErrResourceNotFound) {
		test.Fatalf("disk remained: %v", err)
	}
	page, err := provider.GetLaunchLog(ctx, api.LaunchLogRequest{LaunchID: attempt.LaunchID})
	if err != nil || !page.Incomplete || !page.Finalized || len(page.Records) != 1 {
		test.Fatalf("post-cleanup archive %+v %v", page, err)
	}
}

func exerciseFlociBake(test *testing.T, ctx context.Context, endpoint string, scope Scope, store *Store) {
	test.Helper()
	compute, err := NewLoopbackCompute(nil, endpoint)
	if err != nil {
		test.Fatal(err)
	}
	fixture := Profile{Arch: "amd64", Family: "ubuntu-2404-lts-amd64", Machine: "n2d-standard-2", DiskGiB: 30}
	builder := &NativeBuilder{compute: compute, store: store, config: NativeBuildConfig{Scope: scope, BuildAccount: scope.GuestAccount, PerGuestLimit: time.Minute}}
	source, err := builder.ResolveUbuntu(ctx, fixture)
	if err != nil {
		test.Fatal(err)
	}
	var shape struct{ Name string }
	if err := compute.request(ctx, http.MethodGet, compute.endpoint+zonal(scope, "machineTypes", fixture.Machine), nil, &shape); err != nil || shape.Name != fixture.Machine {
		test.Fatalf("fixture machine lookup %+v %v", shape, err)
	}
	input := BuildInput{Profile: fixture, Ubuntu: source, Commit: BundledCommit, LockDigest: strings.Repeat("0", 64)}
	input.Key = input.CacheKey()
	request, challenge, err := randomFence()
	if err != nil {
		test.Fatal(err)
	}
	resource := preparationResource{Key: request, Kind: "bake", Name: "pulse-bake-" + challenge[:20], Challenge: challenge, SourceID: source.ID, Scope: scope}
	if err := builder.persist(ctx, resource); err != nil {
		test.Fatal(err)
	}
	body := instanceRequest(resource.Name, fixture, scope, source, false, challenge, 5*time.Minute, nil)
	initialize := body["disks"].([]any)[0].(map[string]any)["initializeParams"].(map[string]any)
	initialize["diskType"] = "zones/us-central1-a/diskTypes/pd-balanced"
	operation, err := compute.insert(ctx, scope, request, body)
	if err != nil {
		test.Fatal(err)
	}
	duplicate, err := compute.insert(ctx, scope, request, body)
	if err != nil || duplicate.Name != operation.Name || duplicate.TargetID != operation.TargetID {
		test.Fatalf("request UUID did not deduplicate: %+v %+v %v", operation, duplicate, err)
	}
	operation, err = builder.await(ctx, scope, operation, false)
	if err != nil {
		test.Fatal(err)
	}
	resource.InstanceID = operation.TargetID
	disk, err := compute.Disk(ctx, scope, resource.Name)
	if err != nil {
		test.Fatal(err)
	}
	resource.DiskID = disk.ID
	if err := builder.persist(ctx, resource); err != nil {
		test.Fatal(err)
	}
	if err := builder.stop(ctx, resource); err != nil {
		test.Fatal(err)
	}
	if err := builder.cleanupVM(ctx, resource, true); err != nil {
		test.Fatal(err)
	}
	retained, err := compute.Disk(ctx, scope, resource.Name)
	if err != nil || retained != disk {
		test.Fatalf("source disk not retained: %+v %v", retained, err)
	}
	image, record, err := builder.createImage(ctx, input, resource)
	if err != nil {
		test.Fatal(err)
	}
	if !image.valid() {
		test.Fatalf("unverified image identity %+v", image)
	}
	if err := builder.cleanupVM(ctx, resource, false); err != nil {
		test.Fatal(err)
	}
	if _, err := compute.Disk(ctx, scope, resource.Name); !errors.Is(err, ErrResourceNotFound) {
		test.Fatalf("builder disk not removed: %v", err)
	}
	if visible, err := builder.currentImage(ctx, image); err != nil || visible.ID != image.ID {
		test.Fatalf("image lost after source deletion: %+v %v", visible, err)
	}
	if err := builder.discardImage(ctx, record); err != nil {
		test.Fatal(err)
	}
	if _, err := builder.currentImage(ctx, image); !errors.Is(err, ErrResourceNotFound) {
		test.Fatalf("unpublished image not removed: %v", err)
	}
}
