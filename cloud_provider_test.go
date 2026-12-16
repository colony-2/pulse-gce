package pulsegce

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	api "github.com/colony-2/pulse-provider-api"
)

type stalledCloudBackend struct {
	cloudBackend
	Compute
	arm, amd restImage
	release  <-chan struct{}
	checks   chan struct{}
	inserts  chan Attempt
}

func (backend stalledCloudBackend) cloudImages(context.Context, string) ([]restImage, error) {
	return []restImage{backend.arm, backend.amd}, nil
}

func (backend stalledCloudBackend) cloudImage(_ context.Context, ref ImageRef) (restImage, error) {
	if ref.Name == backend.amd.Name {
		backend.checks <- struct{}{}
		<-backend.release
		return backend.amd, nil
	}
	return backend.arm, nil
}

func (backend stalledCloudBackend) Insert(_ context.Context, spec InstanceSpec) (Operation, error) {
	attempt := spec.Attempt
	backend.inserts <- attempt
	if attempt.LaunchID != "independent" {
		<-backend.release
	}
	return Operation{Name: "operation-test", Done: true, TargetID: "200",
		TargetLink: strings.TrimPrefix(zonal(attempt.Scope, "instances", attempt.VM), "/"),
		Zone:       "projects/" + attempt.Scope.Project + "/zones/" + attempt.Scope.Zone}, nil
}

func (backend stalledCloudBackend) Instance(_ context.Context, _ Scope, name string) (Machine, error) {
	return Machine{ID: "200", Challenge: strings.TrimPrefix(name, "pulse-w-"), BootDisk: name}, nil
}

func (backend stalledCloudBackend) Disk(_ context.Context, _ Scope, name string) (Disk, error) {
	return Disk{ID: "300", Challenge: strings.TrimPrefix(name, "pulse-w-"), SourceImageID: backend.arm.ID}, nil
}

func TestCloudIndependentBatchWhilePreviousIOStaysBlocked(test *testing.T) {
	synctest.Test(test, func(test *testing.T) {
		const limit = 16
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		backend := stalledCloudBackend{
			arm:     testCloudImage("arm64", 100, "2026-01-01T00:00:00Z", "verified-v1"),
			amd:     testCloudImage("amd64", 101, "2026-01-01T00:00:00Z", "verified-v1"),
			release: release, checks: make(chan struct{}, api.MaxBatch), inserts: make(chan Attempt, api.MaxBatch),
		}
		scope := cloudTestScope
		scope.Subnet, scope.GuestAccount = "private-subnet", "guest@test"
		const endpoint = "https://guest.invalid"
		provider, err := New(Config{Owner: "test", Scope: scope, GuestEndpoint: endpoint, ProvisionLimit: time.Second,
			Cloud: &CloudConfig{ImageProject: "image-test", SerialView: "projects/log-test/locations/global/buckets/worker/views/pulse"}}, nil, backend)
		if err != nil {
			test.Fatal(err)
		}
		guest := provider.GuestHandler(verifyFunc(func(context.Context, string, string) (GuestIdentity, error) {
			return GuestIdentity{Project: scope.Project, ProjectNumber: scope.ProjectNumber, Zone: scope.Zone, Account: scope.GuestAccount, InstanceID: "200"}, nil
		}))
		post := func(attempt Attempt, purpose string) *httptest.ResponseRecorder {
			request := httptest.NewRequest(http.MethodPost, guestAudience(endpoint, launchKey(scope, "test", attempt.LaunchID), attempt.Challenge, purpose), nil)
			request.Header.Set("Authorization", "Bearer fake-identity")
			response := httptest.NewRecorder()
			guest.ServeHTTP(response, request)
			return response
		}
		launch := func(id, arch string) api.Launch {
			return api.Launch{LaunchID: id, Allocation: api.Allocation{Base: "ubuntu-26.04-" + arch, CPUMillis: 1000},
				Job: api.JobRef{JobDB: "http://jobdb.invalid", InstanceID: "db", TenantID: "test", JobID: "job"}, Lease: "offline-test-only"}
		}
		submit := func(launches ...api.Launch) <-chan []api.Submission {
			result := make(chan []api.Submission, 1)
			go func() {
				rows, _, err := provider.Submit(context.Background(), launches, api.SubmitOptions{})
				if err != nil {
					test.Error(err)
				}
				result <- rows
			}()
			return result
		}
		old := make([]api.Launch, limit+1)
		for index := range old {
			arch := "arm64"
			if index%2 == 0 {
				arch = "amd64"
			}
			old[index] = launch(fmt.Sprintf("old-%d", index), arch)
		}
		before := submit(old...)
		synctest.Wait()
		if checks, creates := len(backend.checks), len(backend.inserts); checks+creates != limit || checks == 0 || creates == 0 {
			test.Fatalf("expected %d active submissions across preflight and create, got %d + %d", limit, checks, creates)
		}
		attempts := map[string]Attempt{}
		for len(backend.inserts) != 0 {
			attempt := <-backend.inserts
			attempts[attempt.LaunchID] = attempt
		}
		rows := <-before
		if len(rows) != len(old) {
			test.Fatalf("incomplete cutoff reply: %v", rows)
		}
		for index, row := range rows {
			want := api.Unavailable
			if _, dispatched := attempts[old[index].LaunchID]; dispatched {
				want = api.Unknown
			}
			if row.LaunchID != old[index].LaunchID || row.Status != want {
				test.Fatalf("row %d: got %+v, want %s", index, row, want)
			}
		}
		snapshot := slices.Clone(rows)
		after := submit(launch("independent", "arm64"))
		synctest.Wait()
		var independent Attempt
		select {
		case independent = <-backend.inserts:
			if independent.LaunchID != "independent" {
				test.Fatalf("unexpected create: %s", independent.LaunchID)
			}
		default:
			test.Fatalf("independent request never reached backend: %v", <-after)
		}

		unblock()
		synctest.Wait()
		if len(backend.inserts) != 0 || !slices.Equal(rows, snapshot) {
			test.Fatalf("late create, replay or changed submission result: %v", rows)
		}
		if provider.cloud.activeWork != 1 {
			test.Fatalf("late workers changed independent request's admission: %d", provider.cloud.activeWork)
		}
		for _, attempt := range attempts {
			if response := post(attempt, "lease"); response.Code != http.StatusGone || response.Body.Len() != 0 {
				test.Fatalf("old attempt still allowed a lease callback: %d", response.Code)
			}
		}
		if response := post(independent, "lease"); response.Code != http.StatusOK || !strings.Contains(response.Body.String(), "offline-test-only") {
			test.Fatalf("independent lease handoff failed: %d", response.Code)
		}
		if response := post(independent, "receipt"); response.Code != http.StatusNoContent {
			test.Fatalf("independent receipt failed: %d", response.Code)
		}
		if rows := <-after; len(rows) != 1 || rows[0].LaunchID != "independent" || rows[0].Status != api.Accepted {
			test.Fatalf("independent handoff unconfirmed: %v", rows)
		}
		if provider.cloud.activeWork != 0 {
			test.Fatal("capacity retained after independent request completed")
		}
	})
}

func TestCloudSourceRetryRequiresExactRejectionAndAbsence(test *testing.T) {
	for _, mode := range []string{"immediate", "terminal", "generic404", "generic-operation", "wrong-resource", "image-still-there", "leftover", "leftover-check-denied", "operation-gone", "forbidden", "quota", "spot", "5xx"} {
		test.Run(mode, func(test *testing.T) {
			older := testCloudImage("arm64", 9, "2026-01-01T00:00:00Z", "verified-v1")
			newer := testCloudImage("arm64", 10, "2026-01-01T00:00:00Z", "verified-v1")
			unrelated := testCloudImage("amd64", 100, "2026-02-01T00:00:00Z", "verified-v1")
			scope := cloudTestScope
			scope.Subnet, scope.GuestAccount = "private-subnet", "guest@test"
			type insert struct{ name, requestID, image string }
			var mu sync.Mutex
			var inserts []insert
			listCalls := 0
			compute := testREST(test, func(writer http.ResponseWriter, request *http.Request) {
				mu.Lock()
				defer mu.Unlock()
				write := func(value any) { _ = json.NewEncoder(writer).Encode(value) }
				path := request.URL.Path
				detail := func(reason, resource string) map[string]any {
					return map[string]any{"reason": reason, "domain": "compute.googleapis.com", "metadata": map[string]string{"resource": resource}}
				}
				operation := func(status string) map[string]any {
					return map[string]any{"name": "operation-test", "zone": "projects/worker-test/zones/us-central1-a", "targetLink": strings.TrimPrefix(zonal(scope, "instances", inserts[0].name), "/"), "clientOperationId": inserts[0].requestID, "status": status}
				}
				switch {
				case request.Method == http.MethodGet && path == "/projects/image-test/global/images":
					listCalls++
					images := []restImage{older}
					if listCalls > 1 {
						images = []restImage{newer, unrelated}
					}
					write(map[string]any{"items": images})
				case request.Method == http.MethodGet && path == "/"+older.SelfLink:
					if len(inserts) > 0 && mode != "image-still-there" {
						http.NotFound(writer, request)
						return
					}
					write(older)
				case request.Method == http.MethodGet && path == "/"+newer.SelfLink:
					write(newer)
				case request.Method == http.MethodPost && strings.HasSuffix(path, "/instances"):
					var payload struct {
						Name  string
						Disks []struct{ InitializeParams struct{ SourceImage string } }
					}
					if err := json.NewDecoder(request.Body).Decode(&payload); err != nil || len(payload.Disks) != 1 {
						test.Errorf("invalid insert: %+v %v", payload, err)
						writer.WriteHeader(400)
						return
					}
					inserts = append(inserts, insert{payload.Name, request.URL.Query().Get("requestId"), payload.Disks[0].InitializeParams.SourceImage})
					if len(inserts) > 1 {
						writer.WriteHeader(403)
						return
					}
					switch mode {
					case "operation-gone", "terminal", "generic-operation", "spot":
						write(operation("RUNNING"))
					case "forbidden", "5xx", "generic404":
						writer.WriteHeader(map[string]int{"forbidden": 403, "5xx": 503, "generic404": 404}[mode])
					case "quota":
						writer.WriteHeader(403)
						write(map[string]any{"error": map[string]any{"details": []any{detail("QUOTA_EXCEEDED", "")}}})
					default:
						resource := older.SelfLink
						if mode == "wrong-resource" {
							resource = newer.SelfLink
						}
						writer.WriteHeader(404)
						write(map[string]any{"error": map[string]any{"details": []any{detail("SOURCE_IMAGE_NOT_FOUND", resource)}}})
					}
				case request.Method == http.MethodGet && strings.HasSuffix(path, "/operations/operation-test"):
					if mode == "operation-gone" {
						http.NotFound(writer, request)
						return
					}
					wire := operation("DONE")
					opError := map[string]any{"code": "RESOURCE_NOT_FOUND"}
					if mode == "terminal" {
						opError["errorDetails"] = []any{map[string]any{"errorInfo": detail("SOURCE_IMAGE_NOT_FOUND", older.SelfLink)}}
					}
					if mode == "spot" {
						opError["code"] = "ZONE_RESOURCE_POOL_EXHAUSTED"
					}
					wire["error"] = map[string]any{"errors": []any{opError}}
					write(wire)
				case request.Method == http.MethodGet && len(inserts) > 0 && path == zonal(scope, "instances", inserts[0].name):
					http.NotFound(writer, request)
				case request.Method == http.MethodGet && len(inserts) > 0 && path == zonal(scope, "disks", inserts[0].name):
					if mode == "leftover" {
						write(map[string]any{"id": "111"})
						return
					}
					if mode == "leftover-check-denied" {
						writer.WriteHeader(403)
						return
					}
					http.NotFound(writer, request)
				default:
					test.Errorf("unexpected request %s %s", request.Method, request.URL)
					writer.WriteHeader(500)
				}
			})
			provider, err := New(Config{Owner: "test", Scope: scope, GuestEndpoint: "https://guest.invalid", Poll: time.Millisecond, Cloud: &CloudConfig{ImageProject: "image-test", SerialView: "projects/log-test/locations/global/buckets/worker/views/pulse"}}, nil, compute)
			if err != nil {
				test.Fatal(err)
			}
			launch := api.Launch{LaunchID: "one-launch", Allocation: api.Allocation{Base: "ubuntu-26.04-*", CPUMillis: 1000}, Job: api.JobRef{JobDB: "http://jobdb.invalid", InstanceID: "db", TenantID: "test", JobID: "job"}, Lease: "offline-test-only"}
			rows, _, err := provider.Submit(context.Background(), []api.Launch{launch}, api.SubmitOptions{})
			want, count := api.Unavailable, 1
			switch mode {
			case "immediate", "terminal":
				count = 2
			case "5xx", "operation-gone":
				want = api.Unknown
			case "quota", "spot":
				want = api.NoCapacity
			}
			mu.Lock()
			defer mu.Unlock()
			if err != nil || len(rows) != 1 || rows[0].Status != want || len(inserts) != count || listCalls != count {
				test.Fatalf("status/retry mismatch: %+v %v %+v", rows, err, inserts)
			}
			if count == 2 && (inserts[0].name == inserts[1].name || inserts[0].requestID == inserts[1].requestID || inserts[1].image != newer.SelfLink) {
				test.Fatalf("replacement with wrong identity or group: %+v", inserts)
			}
			if provider.cloud.activeWork != 0 {
				test.Fatal("capacity retained outside request")
			}
			provider.cloud.mailboxes.Range(func(_, _ any) bool { test.Error("mailbox survived response"); return false })
		})
	}
}

func TestCloudImageEligibilityRejectsInvalidProvenance(test *testing.T) {
	initial := testCloudImage("amd64", 10, "2026-01-01T00:00:00Z", "verified-v1")
	group := groupScope(cloudTestScope, "test")
	for _, modify := range []func(*restImage){
		func(image *restImage) { image.SourceDiskID = "99" },
		func(image *restImage) { image.Labels[attemptLabel] = strings.Repeat("b", 32) },
		func(image *restImage) { image.Labels["pulse-published"] = "unknown-schema" },
		func(image *restImage) { image.Labels["pulse-scope"] = "another-deployment" },
		func(image *restImage) { image.Deprecated = &struct{ State string }{"DEPRECATED"} },
		func(image *restImage) { image.Status = "CREATING" },
		func(image *restImage) { image.CreationTimestamp = "yesterday" },
	} {
		candidate := initial
		candidate.Labels = maps.Clone(initial.Labels)
		modify(&candidate)
		if _, ok := published(candidate, "image-test", group); ok {
			test.Errorf("invalid image eligible: %+v", candidate)
		}
	}
}
