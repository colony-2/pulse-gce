package pulsegce

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

var cloudTestScope = Scope{Project: "worker-test", ProjectNumber: "1234", Zone: "us-central1-a"}

func testCloudImage(arch string, id int, timestamp, state string) restImage {
	nonce := fmt.Sprintf("%032x", id)
	name := "pulse-i-" + arch + "-" + strconv.FormatInt(int64(id+1), 36) + "-" + nonce
	architecture := "X86_64"
	if arch == "arm64" {
		architecture = "ARM64"
	}
	return restImage{ID: strconv.Itoa(id), Name: name, SelfLink: "projects/image-test/global/images/" + name, Status: "READY", Architecture: architecture,
		CreationTimestamp: timestamp, SourceDiskID: strconv.Itoa(id + 1), LabelFingerprint: "fingerprint", Labels: map[string]string{
			attemptLabel: nonce, "pulse-scope": groupScope(cloudTestScope, "test"), "pulse-contract": imageContract, "pulse-commit": strings.Repeat("a", 40), "pulse-build-a": nonce, "pulse-build-b": nonce, "pulse-published": state,
		}}
}

func testREST(test *testing.T, handler http.HandlerFunc) *RESTCompute {
	test.Helper()
	server := httptest.NewServer(handler)
	test.Cleanup(server.Close)
	compute, err := NewLoopbackCompute(server.Client(), server.URL)
	if err != nil {
		test.Fatal(err)
	}
	compute.logging = server.URL
	return compute
}

func TestCloudImageDiscoveryAndGuardedDeletion(test *testing.T) {
	for _, mode := range []string{"preview", "no-gate", "lost-delete", "mismatch", "wrong-witness", "incomplete-inventory"} {
		test.Run(mode, func(test *testing.T) {
			ctx := context.Background()
			const date = "2026-01-01T00:00:00Z"
			older := testCloudImage("arm64", 9, date, "verified-v1")
			newer := testCloudImage("arm64", 10, "2025-12-31T19:00:00-05:00", "verified-v1")
			amd := testCloudImage("amd64", 12, date, "verified-v1")
			staging := testCloudImage("arm64", 11, date, "")
			foreign := testCloudImage("arm64", 13, date, "verified-v1")
			foreign.Labels["pulse-contract"] = "other"
			wrong := testCloudImage("arm64", 14, date, "verified-v1")
			wrong.Architecture = "X86_64"
			var deletes []string
			compute := testREST(test, func(writer http.ResponseWriter, req *http.Request) {
				path := req.URL.Path
				if req.Method == http.MethodGet && path == "/projects/image-test/global/images" {
					if req.URL.Query().Get("pageToken") == "" {
						_ = json.NewEncoder(writer).Encode(map[string]any{"items": []restImage{older, staging, amd}, "nextPageToken": "second"})
					} else if mode == "incomplete-inventory" {
						writer.WriteHeader(503)
					} else {
						_ = json.NewEncoder(writer).Encode(map[string]any{"items": []restImage{foreign, wrong, newer}})
					}
					return
				}
				if req.Method == http.MethodDelete && path == "/"+older.SelfLink {
					deletes = append(deletes, path)
					conn, _, err := writer.(http.Hijacker).Hijack()
					if err != nil {
						test.Error(err)
						return
					}
					_ = conn.Close()
					return
				}
				if req.Method == http.MethodGet && path == "/"+older.SelfLink {
					if len(deletes) > 0 {
						http.NotFound(writer, req)
						return
					}
					image := older
					if mode == "mismatch" {
						image.ID = "99"
					}
					_ = json.NewEncoder(writer).Encode(image)
					return
				}
				if req.Method == http.MethodGet && path == "/"+newer.SelfLink {
					if mode == "wrong-witness" {
						http.NotFound(writer, req)
						return
					}
					_ = json.NewEncoder(writer).Encode(newer)
					return
				}
				test.Errorf("unexpected API call: %s %s", req.Method, req.URL)
				http.NotFound(writer, req)
			})
			images, err := compute.DiscoverImages(ctx, "image-test", cloudTestScope, "test")
			if mode == "incomplete-inventory" {
				if err == nil {
					test.Fatal("incomplete image listing accepted")
				}
			} else if err != nil || len(images) != 2 || images[0].Image.ID != "12" || images[1].Image.ID != "10" {
				test.Fatalf("discovery: %+v %v", images, err)
			}
			approval := ImageDeletionApproval{TargetProject: "image-test", TargetProjectNumber: "21", Namespace: "pulse-i", PublisherReview: "target-review", RehearsalProject: "rehearsal-test", RehearsalProjectNumber: "22", RehearsalReview: "separate-rehearsal"}
			if mode == "no-gate" {
				approval.PublisherReview = ""
			}
			results, err := compute.CleanImages(ctx, "image-test", cloudTestScope, "test", mode != "preview", approval)
			if mode == "mismatch" || mode == "no-gate" || mode == "incomplete-inventory" {
				if err == nil || len(deletes) != 0 {
					test.Fatalf("gate failed open: %v %v %v", results, err, deletes)
				}
				return
			}
			if err != nil || len(results) != 1 || results[0].Image.ID != "9" || results[0].Witness.ID != "10" {
				test.Fatalf("cleanup: %v %v", results, err)
			}
			if mode == "lost-delete" {
				if results[0].Status != "absent" || !slices.Equal(deletes, []string{"/" + older.SelfLink}) {
					test.Fatalf("delete was replayed or failed reconciliation: %v %v", results, deletes)
				}
			} else if len(deletes) != 0 {
				test.Fatalf("unexpected deletes: %v", deletes)
			}
		})
	}
}

func TestCloudPublicationFingerprintConflictAndLostReply(test *testing.T) {
	image := testCloudImage("arm64", 9, "2026-01-01T00:00:00Z", "")
	verified, ok := staged(image, "image-test", groupScope(cloudTestScope, "test"))
	if !ok {
		test.Fatal("invalid staged fixture")
	}
	writes := 0
	compute := testREST(test, func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/"+image.SelfLink:
			_ = json.NewEncoder(writer).Encode(image)
		case request.Method == http.MethodPost && request.URL.Path == "/"+image.SelfLink+"/setLabels":
			writes++
			var body struct {
				LabelFingerprint string
				Labels           map[string]string
			}
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil || body.LabelFingerprint != image.LabelFingerprint || body.Labels["pulse-published"] != "verified-v1" {
				test.Errorf("invalid label write: %+v %v", body, err)
				writer.WriteHeader(400)
				return
			}
			if writes == 1 {
				image.LabelFingerprint = "latest"
				writer.WriteHeader(412)
				return
			}
			image.Labels = body.Labels
			conn, _, err := writer.(http.Hijacker).Hijack()
			if err != nil {
				test.Error(err)
				return
			}
			_ = conn.Close()
		default:
			test.Errorf("unexpected API call: %s %s", request.Method, request.URL)
			writer.WriteHeader(500)
		}
	})
	builder := &NativeBuilder{compute: compute, config: NativeBuildConfig{Scope: cloudTestScope, Owner: "test", ImageProject: "image-test"}}
	if err := builder.publishImage(context.Background(), verified.ready); err != nil {
		test.Fatal(err)
	}
	if err := builder.publishImage(context.Background(), verified.ready); err != nil || writes != 2 {
		test.Fatalf("publication replay: writes=%d err=%v", writes, err)
	}
}

func TestCloudStagingNameNeverReusedAfterInsertUncertainty(test *testing.T) {
	var names, requests []string
	diskID := "20"
	const challenge = "22222222222222222222222222222222"
	compute := testREST(test, func(writer http.ResponseWriter, request *http.Request) {
		switch {
		case request.Method == http.MethodGet && strings.Contains(request.URL.Path, "/disks/"):
			_ = json.NewEncoder(writer).Encode(map[string]any{"id": diskID, "sourceImageId": "300", "labels": map[string]string{attemptLabel: challenge}})
		case request.Method == http.MethodPost && request.URL.Path == "/projects/image-test/global/images":
			var body struct{ Name, SourceDisk string }
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				test.Error(err)
				return
			}
			names = append(names, body.Name)
			requests = append(requests, request.URL.Query().Get("requestId"))
			if !strings.HasPrefix(body.SourceDisk, "projects/worker-test/zones/us-central1-a/disks/pulse-bake-") || !imageNamePattern.MatchString(body.Name) {
				test.Errorf("bad staging request: %+v", body)
			}
			if len(names) == 1 {
				conn, _, err := writer.(http.Hijacker).Hijack()
				if err != nil {
					test.Error(err)
					return
				}
				_ = conn.Close()
				return
			}
			writer.WriteHeader(409)
		default:
			test.Errorf("unexpected cloud call: %v", request.URL)
			io.WriteString(writer, `{}`)
		}
	})
	input := BuildInput{Profile: Profiles()[0], Commit: strings.Repeat("a", 40), Key: strings.Repeat("b", 64)}
	for index := range 2 {
		diskID = strconv.Itoa(20 + index)
		builder := &NativeBuilder{compute: compute, config: NativeBuildConfig{Scope: cloudTestScope, Owner: "test", ImageProject: "image-test"}}
		resource := preparationResource{Scope: cloudTestScope, Name: fmt.Sprintf("pulse-bake-fresh-%d", index), DiskID: diskID, SourceID: "300", Challenge: challenge}
		ref, _, err := builder.createStagingImage(context.Background(), input, resource)
		if err == nil || !strings.HasPrefix(ref.Name, "pulse-i-arm64-"+strconv.FormatInt(int64(20+index), 36)+"-") {
			test.Fatalf("missing staged diagnostic: %+v, %v", ref, err)
		}
	}
	if len(names) != 2 || names[0] == names[1] || requests[0] == "" || requests[0] == requests[1] {
		test.Fatalf("staging replay: %v %v", names, requests)
	}
}

func TestCloudTwoCleanersAndNewPublication(test *testing.T) {
	for _, newerFirst := range []bool{false, true} {
		test.Run(fmt.Sprintf("delete-newer-first-%t", newerFirst), func(test *testing.T) {
			const date = "2026-01-01T00:00:00Z"
			older := testCloudImage("arm64", 20, date, "verified-v1")
			middle := testCloudImage("arm64", 21, date, "verified-v1")
			newest := testCloudImage("arm64", 22, date, "verified-v1")
			group := groupScope(cloudTestScope, "test")
			pub := func(image restImage) publishedImage {
				result, ok := published(image, "image-test", group)
				if !ok {
					test.Fatal("invalid image fixture")
				}
				return result
			}
			olderPub, middlePub, newestPub := pub(older), pub(middle), pub(newest)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			var lock sync.Mutex
			images := map[string]restImage{"/" + older.SelfLink: older, "/" + middle.SelfLink: middle}
			verifiedOlder := make(chan struct{}, 1)
			resume := make(chan struct{})
			var resumeOnce sync.Once
			unblock := func() { resumeOnce.Do(func() { close(resume) }) }
			defer unblock()
			var writes []string
			compute := testREST(test, func(writer http.ResponseWriter, request *http.Request) {
				path := request.URL.Path
				if request.Method == http.MethodDelete && path == "/"+older.SelfLink {
					verifiedOlder <- struct{}{}
					select {
					case <-resume:
					case <-request.Context().Done():
						return
					}
				}
				lock.Lock()
				defer lock.Unlock()
				image, ok := images[path]
				if !ok {
					http.NotFound(writer, request)
					return
				}
				switch request.Method {
				case http.MethodGet:
					_ = json.NewEncoder(writer).Encode(image)
				case http.MethodDelete:
					writes = append(writes, path)
					delete(images, path)
					_ = json.NewEncoder(writer).Encode(map[string]string{"status": "DONE", "targetId": image.ID})
				default:
					test.Errorf("unexpected method: %s", request.Method)
				}
			})
			first := make(chan error, 1)
			go func() { _, err := compute.deleteOlder(ctx, "image-test", group, olderPub, middlePub); first <- err }()
			select {
			case <-verifiedOlder:
			case <-ctx.Done():
				test.Fatal("first cleaner never verified candidate and witness")
			}
			lock.Lock()
			images["/"+newest.SelfLink] = newest
			lock.Unlock()
			if !newerFirst {
				unblock()
				if err := <-first; err != nil {
					test.Fatal(err)
				}
			}
			status, err := compute.deleteOlder(ctx, "image-test", group, middlePub, newestPub)
			if err != nil || status != "absent" {
				test.Fatalf("second cleaner failed: %s %v", status, err)
			}
			if newerFirst {
				unblock()
				if err := <-first; err != nil {
					test.Fatal(err)
				}
			}
			lock.Lock()
			defer lock.Unlock()
			if len(writes) != 2 || len(images) != 1 || images["/"+newest.SelfLink].ID != newest.ID {
				test.Fatalf("newest witness lost: writes=%v images=%v", writes, images)
			}
		})
	}
}
