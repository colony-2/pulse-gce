package pulsegce_test

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	gce "github.com/colony-2/pulse-gce"
	api "github.com/colony-2/pulse-provider-api"
	"github.com/colony-2/pulse-provider-api/plugin"
)

const loopbackLease = "SENTINEL-loopback-only-lease\x00with exact bytes\n"

type identityFunc func(context.Context, string, string) (gce.GuestIdentity, error)

func (verify identityFunc) Verify(ctx context.Context, token, audience string) (gce.GuestIdentity, error) {
	return verify(ctx, token, audience)
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (trip roundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return trip(request)
}

func TestCloudReverseDeadlineAndRestart(test *testing.T) {
	for _, tighter := range []string{"caller", "sdk"} {
		test.Run(tighter, func(test *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			scope := gce.Scope{Project: "worker-test", ProjectNumber: "1234", Zone: "us-central1-a", Subnet: "subnet", GuestAccount: "guest@test"}
			group := sha256.Sum256([]byte("worker-test\x001234\x00us-central1-a\x00cloud"))
			keyFor := func(id string) string {
				key := sha256.Sum256([]byte(fmt.Sprintf("%x\x00%s", group[:16], id)))
				return fmt.Sprintf("%x", key[:24])
			}
			aws := httptest.NewUnstartedServer(nil)
			defer aws.Close()
			endpoint := "https://" + aws.Listener.Addr().String()
			var guest http.Handler
			var guestMu sync.RWMutex
			aws.Config.Handler = http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				guestMu.RLock()
				handler := guest
				guestMu.RUnlock()
				handler.ServeHTTP(writer, request)
			})
			aws.StartTLS()
			const nonce = "11111111111111111111111111111111"
			const image = "pulse-i-arm64-k-" + nonce
			imagePath := "projects/image-test/global/images/" + image
			candidate := map[string]any{"id": "100", "name": image, "selfLink": imagePath, "architecture": "ARM64", "status": "READY", "creationTimestamp": "2026-01-01T00:00:00Z", "sourceDiskId": "20",
				"labels": map[string]string{"pulse-attempt": nonce, "pulse-scope": fmt.Sprintf("%x", group[:16]), "pulse-contract": "ubuntu2604-v1", "pulse-commit": strings.Repeat("a", 40), "pulse-build-a": nonce, "pulse-build-b": nonce, "pulse-published": "verified-v1"}}
			const amdImage = "pulse-i-amd64-k-" + nonce
			const amdPath = "projects/image-test/global/images/" + amdImage
			amdCandidate := map[string]any{"id": "101", "name": amdImage, "selfLink": amdPath, "architecture": "X86_64", "status": "READY", "creationTimestamp": "2026-01-01T00:00:00Z", "sourceDiskId": "20", "labels": candidate["labels"]}
			const refreshNonce = "22222222222222222222222222222222"
			const refreshImage = "pulse-i-arm64-l-" + refreshNonce
			const refreshPath = "projects/image-test/global/images/" + refreshImage
			refresh := map[string]any{"id": "102", "name": refreshImage, "selfLink": refreshPath, "architecture": "ARM64", "status": "READY", "creationTimestamp": "2026-02-01T00:00:00Z", "sourceDiskId": "21",
				"labels": map[string]string{"pulse-attempt": refreshNonce, "pulse-scope": fmt.Sprintf("%x", group[:16]), "pulse-contract": "ubuntu2604-v1", "pulse-commit": strings.Repeat("b", 40), "pulse-build-a": refreshNonce, "pulse-build-b": refreshNonce, "pulse-published": "verified-v1"}}
			var published atomic.Bool
			var mu sync.Mutex
			calls := map[string]int{}
			bootPaths := map[string]string{}
			bootIDs := map[string]string{}
			var slowName, receiptName, leaseName string
			started := make(chan struct{}, 8)
			leaseSeen := make(chan struct{}, 8)
			guestDone := make(chan error, 1)
			stalled := make(chan string, 3)
			const stallHeader = "Pulse-Test-Stall"
			release := make(chan struct{})
			unblock := sync.OnceFunc(func() { close(release) })
			defer unblock()
			post := func(purpose, key, name string) (int, error) {
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint+"/v1/"+purpose+"/"+key+"/"+strings.TrimPrefix(name, "pulse-w-"), nil)
				if err != nil {
					return 0, err
				}
				request.Header.Set("Authorization", "Bearer identity:"+request.URL.String())
				response, err := aws.Client().Do(request)
				if err != nil {
					return 0, err
				}
				defer response.Body.Close()
				if purpose == "lease" && response.StatusCode == http.StatusOK {
					var wire struct{ Lease api.Lease }
					if err := json.NewDecoder(response.Body).Decode(&wire); err != nil || wire.Lease != loopbackLease {
						return 0, errors.New("invalid handoff")
					}
				}
				return response.StatusCode, nil
			}
			computeServer := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				path := request.URL.Path
				writer.Header().Set("Content-Type", "application/json")
				write := func(value any) { _ = json.NewEncoder(writer).Encode(value) }
				switch {
				case request.Method == http.MethodGet && path == "/projects/image-test/global/images":
					images := []any{candidate, amdCandidate}
					if published.Load() {
						images = append(images, refresh)
					}
					write(map[string]any{"items": images})
				case request.Method == http.MethodGet && path == "/"+imagePath:
					write(candidate)
				case request.Method == http.MethodGet && path == "/"+refreshPath && published.Load():
					write(refresh)
				case request.Method == http.MethodGet && path == "/"+amdPath:
					writer.Header().Set(stallHeader, "preflight")
					write(amdCandidate)
				case request.Method == http.MethodPost && strings.HasSuffix(path, "/instances"):
					var body struct {
						Name   string
						Labels map[string]string
						Disks  []struct{ InitializeParams struct{ SourceImage string } }
					}
					if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
						test.Error(err)
						return
					}
					key := body.Labels["pulse-launch-key"]
					mu.Lock()
					calls[key]++
					if len(body.Disks) == 1 {
						source := body.Disks[0].InitializeParams.SourceImage
						bootPaths[key] = source
						bootIDs[body.Name] = map[string]string{imagePath: "100", amdPath: "101", refreshPath: "102"}[source]
					}
					if key == keyFor("slow-insert") {
						slowName = body.Name
					}
					if key == keyFor("slow-receipt") {
						receiptName = body.Name
					}
					if key == keyFor("slow-lease") {
						leaseName = body.Name
					}
					mu.Unlock()
					if key == keyFor("lost-link") {
						started <- struct{}{}
						<-request.Context().Done()
						return
					}
					if key == keyFor("slow-insert") {
						writer.Header().Set(stallHeader, "insert")
					}
					write(map[string]any{"name": "operation-fixture", "status": "DONE", "targetId": "200", "targetLink": strings.TrimPrefix(path, "/") + "/" + body.Name, "zone": "projects/worker-test/zones/us-central1-a"})
					if key == keyFor("slow-insert") {
						return
					}
					go func() {
						for ctx.Err() == nil {
							code, err := post("lease", key, body.Name)
							if key == keyFor("slow-lease") && (err != nil || code != http.StatusConflict) {
								if err != nil || code != http.StatusGone {
									err = fmt.Errorf("in-flight lease after cutoff: %d %w", code, err)
								}
								guestDone <- err
								return
							}
							if err != nil {
								return
							}
							if code == http.StatusConflict {
								time.Sleep(time.Millisecond)
								continue
							}
							if code != http.StatusOK {
								return
							}
							if key == keyFor("slow-receipt") {
								leaseSeen <- struct{}{}
								return
							}
							if code, err := post("receipt", key, body.Name); err != nil || code != http.StatusNoContent {
								test.Errorf("receipt: %d %v", code, err)
							}
							return
						}
					}()
				case request.Method == http.MethodGet && strings.Contains(path, "/instances/pulse-w-"):
					name := path[strings.LastIndexByte(path, '/')+1:]
					write(map[string]any{"id": "200", "labels": map[string]string{"pulse-attempt": strings.TrimPrefix(name, "pulse-w-")}, "disks": []any{map[string]any{"boot": true, "autoDelete": true, "source": strings.Replace(path, "/instances/", "/disks/", 1)}}})
				case request.Method == http.MethodGet && strings.Contains(path, "/disks/pulse-w-"):
					name := path[strings.LastIndexByte(path, '/')+1:]
					mu.Lock()
					if name == leaseName {
						writer.Header().Set(stallHeader, "guest-disk")
					}
					sourceID := bootIDs[name]
					mu.Unlock()
					write(map[string]any{"id": "300", "sourceImageId": sourceID, "labels": map[string]string{"pulse-attempt": strings.TrimPrefix(name, "pulse-w-")}})
				default:
					test.Errorf("unexpected cloud request %s %s", request.Method, request.URL)
					http.NotFound(writer, request)
				}
			}))
			defer computeServer.Close()
			base := computeServer.Client().Transport
			client := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				response, err := base.RoundTrip(request)
				if err != nil {
					return nil, err
				}
				if probe := response.Header.Get(stallHeader); probe != "" {
					body, readErr := io.ReadAll(response.Body)
					_ = response.Body.Close()
					if readErr != nil {
						return nil, readErr
					}
					response.Body = io.NopCloser(strings.NewReader(string(body)))
					<-request.Context().Done()
					stalled <- probe
					<-release
				}
				return response, nil
			})}
			compute, err := gce.NewLoopbackCompute(client, computeServer.URL)
			if err != nil {
				test.Fatal(err)
			}
			makeProvider := func() *gce.Provider {
				provider, err := gce.New(gce.Config{Scope: scope, Owner: "cloud", GuestEndpoint: endpoint, Cloud: &gce.CloudConfig{ImageProject: "image-test", SerialView: "projects/logging-test/locations/global/buckets/workers/views/pulse-serial"}}, compute)
				if err != nil {
					test.Fatal(err)
				}
				guestMu.Lock()
				guest = provider.GuestHandler(identityFunc(func(_ context.Context, token, audience string) (gce.GuestIdentity, error) {
					if token != "identity:"+audience {
						return gce.GuestIdentity{}, errors.New("wrong audience")
					}
					return gce.GuestIdentity{Project: scope.Project, ProjectNumber: scope.ProjectNumber, Zone: scope.Zone, Account: scope.GuestAccount, InstanceID: "200"}, nil
				}))
				guestMu.Unlock()
				return provider
			}
			provider := makeProvider()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				test.Fatal(err)
			}
			defer listener.Close()
			sdkTimeout, callerTimeout := 2*time.Second, 750*time.Millisecond
			if tighter == "sdk" {
				sdkTimeout, callerTimeout = callerTimeout, sdkTimeout
			}
			key := []byte(strings.Repeat("x", 40))
			collector, err := plugin.StartCollector(ctx, listener, plugin.CollectorOptions{CallTimeout: sdkTimeout, AuthMode: plugin.ReverseAuthMutualKey, MutualKeys: map[string][]byte{"cloud": key}, TLSConfig: &tls.Config{Certificates: aws.TLS.Certificates, NextProtos: []string{plugin.ReverseKeyALPN}, MinVersion: tls.VersionTLS13}})
			if err != nil {
				test.Fatal(err)
			}
			defer collector.Close()
			roots := x509.NewCertPool()
			roots.AddCert(aws.Certificate())
			directory := test.TempDir()
			run := func(provider *gce.Provider) (context.CancelFunc, chan error) {
				reverseCtx, stop := context.WithCancel(ctx)
				done := make(chan error, 1)
				go func() {
					done <- plugin.Run(reverseCtx, func(context.Context, plugin.Init) (api.Provider, plugin.Cleanup, error) { return provider, nil, nil }, plugin.RunOptions{
						Address: listener.Addr().String(), Init: plugin.Initialization{Name: "cloud", BaseDir: directory}, AuthMode: plugin.ReverseAuthMutualKey, MutualKey: key, TLSConfig: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", NextProtos: []string{plugin.ReverseKeyALPN}, MinVersion: tls.VersionTLS13},
					})
				}()
				return stop, done
			}
			stop, done := run(provider)
			defer func() {
				unblock()
				stop()
				if done != nil {
					<-done
				}
			}()
			lookup := func() *plugin.Connection {
				for ctx.Err() == nil {
					snapshot, err := collector.Snapshot()
					if err != nil {
						test.Fatal(err)
					}
					if len(snapshot.Providers) == 1 {
						return snapshot.Providers[0].Provider.(*plugin.Connection)
					}
					time.Sleep(time.Millisecond)
				}
				test.Fatal("provider not registered")
				return nil
			}
			launch := func(id string) api.Launch {
				return api.Launch{LaunchID: id, Allocation: api.Allocation{Base: "ubuntu-26.04-arm64", CPUMillis: 1000}, Job: api.JobRef{JobDB: "http://jobdb.invalid", InstanceID: "db", TenantID: "test", JobID: "same-job"}, Lease: loopbackLease}
			}
			remote := lookup()
			decline := launch("decline")
			decline.TimeoutSeconds = 1
			preflight := launch("slow-preflight")
			preflight.Base = "ubuntu-26.04-amd64"
			batch := []api.Launch{launch("slow-insert"), launch("slow-receipt"), launch("fast"), preflight, launch("slow-lease"), decline}
			for index := len(batch); index < api.MaxBatch; index++ {
				item := decline
				item.LaunchID = fmt.Sprintf("decline-%d", index)
				batch = append(batch, item)
			}
			call, doneCall := context.WithTimeout(ctx, callerTimeout)
			rows, observations, _, err := remote.SubmitDetailed(call, batch, api.SubmitOptions{})
			doneCall()
			if err != nil || observations.Capture != "complete" || len(rows) != api.MaxBatch {
				test.Fatalf("mixed reply lost: %+v %v", observations, err)
			}
			for index, row := range rows {
				want := api.Unsupported
				if index < 5 {
					want = []api.Status{api.Unknown, api.Unknown, api.Accepted, api.Unavailable, api.Unknown}[index]
				}
				if row.LaunchID != batch[index].LaunchID || row.Status != want || (want == api.Accepted) != (row.Reason == "") {
					test.Fatalf("row %d: %+v", index, row)
				}
			}
			if rows[0].Reason == rows[1].Reason {
				test.Fatal("uncertainty reasons not differentiated")
			}
			select {
			case <-leaseSeen:
			case <-ctx.Done():
				test.Fatal("missing verified guest handoff")
			}
			stalls := map[string]bool{}
			for range 3 {
				select {
				case probe := <-stalled:
					stalls[probe] = true
				case <-ctx.Done():
					test.Fatal("I/O did not stay blocked after cancellation")
				}
			}
			if !stalls["insert"] || !stalls["preflight"] || !stalls["guest-disk"] {
				test.Fatalf("reply did not precede release of stalled I/O: %v", stalls)
			}
			mu.Lock()
			name, receipt := slowName, receiptName
			mu.Unlock()
			if code, err := post("receipt", keyFor("slow-receipt"), receipt); err != nil || code != http.StatusGone {
				test.Fatalf("late receipt: %d %v", code, err)
			}
			unblock()
			select {
			case err := <-guestDone:
				if err != nil {
					test.Fatal(err)
				}
			case <-ctx.Done():
				test.Fatal("in-flight guest did not exit after release")
			}
			if code, err := post("lease", keyFor("slow-insert"), name); err != nil || code != http.StatusGone {
				test.Fatalf("late lease: %d %v", code, err)
			}
			published.Store(true)
			rows, _, _, err = remote.SubmitDetailed(ctx, []api.Launch{launch("after-refresh")}, api.SubmitOptions{})
			if err != nil || len(rows) != 1 || rows[0].Status != api.Accepted {
				test.Fatalf("refresh handoff without restart: %v %v", rows, err)
			}
			mu.Lock()
			previous, next := bootPaths[keyFor("fast")], bootPaths[keyFor("after-refresh")]
			mu.Unlock()
			if previous != imagePath || next != refreshPath {
				test.Fatalf("accepted and new worker image paths: %q, %q", previous, next)
			}
			short, stopShort := context.WithTimeout(ctx, 180*time.Millisecond)
			rows, observations, _, err = remote.SubmitDetailed(short, []api.Launch{launch("not-sent")}, api.SubmitOptions{})
			stopShort()
			if err != nil || observations.Capture != "complete" || len(rows) != 1 || rows[0].Status != api.Unavailable {
				test.Fatalf("short reply: %v %v", rows, err)
			}
			type result struct {
				rows    []api.Submission
				capture string
				err     error
			}
			lost := make(chan result, 1)
			go func() {
				rows, capture, _, err := remote.SubmitDetailed(ctx, []api.Launch{launch("lost-link"), decline}, api.SubmitOptions{})
				lost <- result{rows, capture.Capture, err}
			}()
			select {
			case <-started:
			case <-ctx.Done():
				test.Fatal("disconnect probe never dispatched")
			}
			stop()
			<-done
			done = nil
			missing := <-lost
			if missing.err == nil || missing.capture != "not_captured" || len(missing.rows) != 2 || missing.rows[0].Status != api.Unknown || missing.rows[1].Status != api.Unknown {
				test.Fatalf("lost reply: %+v", missing)
			}
			stop, done = run(makeProvider())
			for lookup() == remote {
				time.Sleep(time.Millisecond)
			}
			rows, _, _, err = lookup().SubmitDetailed(ctx, []api.Launch{launch("later-new-launch-id")}, api.SubmitOptions{})
			if err != nil || len(rows) != 1 || rows[0].Status != api.Accepted {
				test.Fatalf("fresh independent handoff: %v %v", rows, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(calls) != 7 || calls[keyFor("not-sent")] != 0 || calls[keyFor("slow-preflight")] != 0 {
				test.Fatalf("unexpected sends: %v", calls)
			}
			for _, count := range calls {
				if count != 1 {
					test.Fatalf("replayed create: %v", calls)
				}
			}
			if files, err := os.ReadDir(directory); err != nil || len(files) != 0 {
				test.Fatalf("state written: %v %v", files, err)
			}
		})
	}
}
