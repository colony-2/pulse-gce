package pulsegce_test

import (
	"bytes"
	"context"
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
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	gce "github.com/colony-2/pulse-gce"
	"github.com/colony-2/pulse-gce/cli"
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

type followOutput struct {
	bytes.Buffer
	once  sync.Once
	first chan struct{}
}

func (output *followOutput) Write(data []byte) (int, error) {
	size, err := output.Buffer.Write(data)
	output.once.Do(func() { close(output.first) })
	return size, err
}

func TestReverseGuestFollowAndHistoryAfterDeletion(test *testing.T) {
	for _, hold := range []bool{false, true} {
		test.Run(map[bool]string{false: "drained", true: "nonzero_with_undrained_descendant"}[hold], func(test *testing.T) {
			ctx, cancel := context.WithTimeout(context.Background(), 12*time.Second)
			defer cancel()
			guestServer := httptest.NewUnstartedServer(nil)
			defer guestServer.Close()
			endpoint := "https://" + guestServer.Listener.Addr().String()
			provider, store, directory := gce.NewLoopbackWorkerForTest(test, endpoint)
			const launchID = "loopback-worker"
			var attempt gce.Attempt
			var assigned sync.Once
			ready := make(chan struct{})
			defer assigned.Do(func() { close(ready) })
			guestServer.Config.Handler = provider.GuestHandler(identityFunc(func(ctx context.Context, token, audience string) (gce.GuestIdentity, error) {
				select {
				case <-ready:
				case <-ctx.Done():
					return gce.GuestIdentity{}, ctx.Err()
				}
				leasePath := endpoint + "/v1/lease/" + launchID + "/" + attempt.Challenge
				ingestPath := endpoint + "/v1/ingest/" + launchID + "/" + attempt.Challenge
				identity := gce.GuestIdentity{Project: attempt.Scope.Project, ProjectNumber: attempt.Scope.ProjectNumber, Zone: attempt.Scope.Zone, Account: attempt.Scope.GuestAccount, InstanceID: attempt.InstanceID}
				switch {
				case token == "identity:"+audience && (audience == leasePath || audience == ingestPath):
				case token == "wrong-instance" && audience == leasePath:
					identity.InstanceID = "500"
				default:
					return gce.GuestIdentity{}, errors.New("wrong token or audience")
				}
				return identity, nil
			}))
			guestServer.StartTLS()
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				test.Fatal(err)
			}
			defer listener.Close()
			key := []byte(strings.Repeat("x", 40))
			collector, err := plugin.StartCollector(ctx, listener, plugin.CollectorOptions{AuthMode: plugin.ReverseAuthMutualKey, MutualKeys: map[string][]byte{"loopback": key}, TLSConfig: &tls.Config{Certificates: guestServer.TLS.Certificates, NextProtos: []string{plugin.ReverseKeyALPN}, MinVersion: tls.VersionTLS13}})
			if err != nil {
				test.Fatal(err)
			}
			defer collector.Close()
			roots := x509.NewCertPool()
			roots.AddCert(guestServer.Certificate())
			reverse := make(chan error, 1)
			go func() {
				reverse <- plugin.Run(ctx, func(context.Context, plugin.Init) (api.Provider, plugin.Cleanup, error) {
					return provider, nil, nil
				}, plugin.RunOptions{Address: listener.Addr().String(), Init: plugin.Initialization{Name: "loopback", BaseDir: directory}, AuthMode: plugin.ReverseAuthMutualKey, MutualKey: key, TLSConfig: &tls.Config{RootCAs: roots, ServerName: "127.0.0.1", NextProtos: []string{plugin.ReverseKeyALPN}, MinVersion: tls.VersionTLS13}})
			}()
			defer func() {
				cancel()
				if reverse != nil {
					<-reverse
				}
			}()
			var remote api.ProviderWithLaunchLogs
			for remote == nil {
				snapshot, err := collector.Snapshot()
				if err != nil {
					test.Fatal(err)
				}
				for _, entry := range snapshot.Providers {
					if entry.ID == "loopback" {
						remote, _ = entry.Provider.(api.ProviderWithLaunchLogs)
					}
				}
				if remote == nil {
					select {
					case err := <-reverse:
						reverse = nil
						test.Fatalf("reverse provider stopped before registering: %v", err)
					case <-ctx.Done():
						test.Fatal("real provider never registered")
					case <-time.After(time.Millisecond):
					}
				}
			}
			launch := api.Launch{LaunchID: launchID, Allocation: api.Allocation{Base: "ubuntu-26.04-arm64", CPUMillis: 1000}, Job: api.JobRef{JobDB: "http://jobdb.invalid/test", InstanceID: "db", TenantID: "test", JobID: "job"}, Lease: loopbackLease}
			unsupported := launch
			unsupported.LaunchID = "unsupported-timeout"
			unsupported.TimeoutSeconds = 1
			received := make(chan api.LaunchLog, 16)
			firstCallback := make(chan struct{}, 1)
			rows, subscription, err := remote.Submit(ctx, []api.Launch{launch, unsupported}, api.SubmitOptions{Listener: &api.ListenOptions{Context: ctx, OnLog: func(ctx context.Context, record api.LaunchLog) error {
				select {
				case received <- record:
				case <-ctx.Done():
					return ctx.Err()
				}
				if record.LaunchID == launchID && record.Sequence == 1 {
					firstCallback <- struct{}{}
				}
				return nil
			}}})
			if err != nil || subscription == nil || len(rows) != 2 || rows[0].Status != api.Accepted || rows[1].Status != api.Unsupported {
				test.Fatalf("reverse submit: %+v %v", rows, err)
			}
			defer subscription.Stop()
			attempt, err = store.Attempt(ctx, launchID)
			if err != nil {
				test.Fatal(err)
			}
			assigned.Do(func() { close(ready) })
			leaseURL := endpoint + "/v1/lease/" + launchID + "/" + attempt.Challenge
			post := func(token string, status int) {
				request, err := http.NewRequestWithContext(ctx, http.MethodPost, leaseURL, nil)
				if err != nil {
					test.Fatal(err)
				}
				request.Header.Set("Authorization", "Bearer "+token)
				response, err := guestServer.Client().Do(request)
				if err != nil {
					test.Fatal(err)
				}
				defer response.Body.Close()
				body, err := io.ReadAll(response.Body)
				if err != nil || response.StatusCode != status || len(body) != 0 {
					test.Fatalf("unexpected lease response %d (body length %d): %v", response.StatusCode, len(body), err)
				}
			}
			post("wrong-instance", http.StatusConflict)
			metadata := &http.Client{Transport: roundTripFunc(func(request *http.Request) (*http.Response, error) {
				body := "15"
				if strings.HasSuffix(request.URL.Path, "/identity") {
					if request.Header.Get("Metadata-Flavor") != "Google" || request.URL.Query().Get("format") != "full" {
						return nil, errors.New("malformed metadata identity request")
					}
					body = "identity:" + request.URL.Query().Get("audience")
				}
				return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Metadata-Flavor": {"Google"}}, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			output := &followOutput{first: make(chan struct{})}
			var warnings bytes.Buffer
			cmd := cli.NewCommand()
			cmd.SetArgs([]string{"--state-dir", directory, "logs", launchID, "--json", "--follow", "--poll-interval=5ms"})
			cmd.SetOut(output)
			cmd.SetErr(&warnings)
			followed := make(chan error, 1)
			go func() { followed <- cmd.ExecuteContext(ctx) }()
			defer func() {
				if followed != nil {
					cancel()
					<-followed
				}
			}()
			files := test.TempDir()
			guestDone := make(chan error, 1)
			go func() {
				guestDone <- gce.RunLoopbackGuestForTest(ctx, attempt, endpoint, metadata, guestServer.Client(), func(ctx context.Context, args []string) *exec.Cmd {
					child := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestLoopbackWorkerProcess$", "--"}, args...)...)
					child.Env = []string{"PULSE_TEST_CHILD=worker", "PULSE_TEST_FILES=" + files, "PULSE_TEST_HOLD=" + strconv.FormatBool(hold), "GORACE=atexit_sleep_ms=0"}
					child.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
					return child
				}, 150*time.Millisecond)
			}()
			defer func() {
				if guestDone != nil {
					cancel()
					<-guestDone
				}
			}()
			select {
			case <-output.first:
			case <-ctx.Done():
				test.Fatal("CLI did not receive the live start record")
			}
			select {
			case <-firstCallback:
			case <-subscription.Done():
				result, err := subscription.Wait(ctx)
				test.Fatalf("reverse submit listener ended before live start: %+v %v", result, err)
			case <-ctx.Done():
				test.Fatal("reverse submit listener did not receive the live start record")
			}
			post("identity:"+leaseURL, http.StatusGone)
			if err := os.WriteFile(filepath.Join(files, "exit"), nil, 0600); err != nil {
				test.Fatal(err)
			}
			guestErr := <-guestDone
			guestDone = nil
			followErr := <-followed
			followed = nil
			if guestErr != nil || followErr != nil {
				test.Fatalf("guest: %v; follow: %v (%s)", guestErr, followErr, warnings.String())
			}
			listenerResult, err := subscription.Wait(ctx)
			if err != nil || listenerResult.Reason != api.ListenerSourcesClosed {
				test.Fatalf("reverse submit listener: %+v %v", listenerResult, err)
			}
			for {
				if err := provider.Reconcile(ctx); err != nil {
					test.Fatal(err)
				}
				ended, err := store.Attempt(ctx, launchID)
				if err != nil || ended.ExitCode == nil || *ended.ExitCode != 23 {
					test.Fatalf("expected native nonzero exit, got %+v %v; transcript: %s", ended, err, output.String())
				}
				if !ended.CleanedAt.IsZero() {
					break
				}
				select {
				case <-ctx.Done():
					test.Fatal("VM cleanup did not finish")
				case <-time.After(5 * time.Millisecond):
				}
			}
			request := api.LaunchLogRequest{LaunchID: launchID, PageSize: 1}
			var history []api.LaunchLogRecord
			for {
				page, err := remote.GetLaunchLog(ctx, request)
				if err != nil || !page.Finalized || page.Incomplete != hold || len(page.Records) != 1 {
					test.Fatalf("unexpected post-deletion page %+v %v", page, err)
				}
				history = append(history, page.Records...)
				if !page.HasMore {
					break
				}
				request.PageToken = page.NextPageToken
			}
			decoder := json.NewDecoder(&output.Buffer)
			var live []api.LaunchLogRecord
			for decoder.More() {
				var record api.LaunchLogRecord
				if err := decoder.Decode(&record); err != nil {
					test.Fatal(err)
				}
				live = append(live, record)
			}
			if !reflect.DeepEqual(history, live) {
				test.Fatalf("CLI follow and reverse paged history differ\nfollow: %+v\nhistory: %+v", live, history)
			}
			var callbacks []api.LaunchLogRecord
			for range len(received) {
				record := <-received
				if record.LaunchID != launchID {
					test.Fatalf("unexpected launch in callback: %s", record.LaunchID)
				}
				callbacks = append(callbacks, api.LaunchLogRecord{Sequence: record.Sequence, Timestamp: record.Timestamp, Source: record.Source, Data: record.Data})
			}
			if !reflect.DeepEqual(history, callbacks) {
				test.Fatalf("reverse submit listener and paged history differ\nlistener: %+v\nhistory: %+v", callbacks, history)
			}
			state := api.SourceClosed
			if hold {
				state = api.SourceInterrupted
			}
			var wantCoverage []api.SourceStatus
			for _, source := range []api.LogSource{api.LogSourceLaunch, api.LogSourceStdout, api.LogSourceStderr} {
				status := api.SourceStatus{LaunchID: launchID, Source: source, State: state, Closed: true}
				if hold {
					status.Cause = api.ErrLogSource
				}
				for _, record := range callbacks {
					if record.Source == source {
						status.LastSequence = record.Sequence
					}
				}
				wantCoverage = append(wantCoverage, status)
			}
			for _, source := range []api.LogSource{api.LogSourceLaunch, api.LogSourceStdout, api.LogSourceStderr} {
				wantCoverage = append(wantCoverage, api.SourceStatus{LaunchID: unsupported.LaunchID, Source: source, State: api.SourceUnavailable})
			}
			if !reflect.DeepEqual(listenerResult.Coverage, wantCoverage) {
				test.Fatalf("reverse coverage: %+v, want %+v", listenerResult.Coverage, wantCoverage)
			}
			var stdout, stderr []byte
			var lifecycle []string
			for _, record := range history {
				if bytes.Contains(record.Data, []byte("SENTINEL-loopback-only")) {
					test.Fatal("supplied lease escaped into transcript")
				}
				switch record.Source {
				case api.LogSourceStdout:
					stdout = append(stdout, record.Data...)
				case api.LogSourceStderr:
					stderr = append(stderr, record.Data...)
				case api.LogSourceLaunch:
					lifecycle = append(lifecycle, string(record.Data))
				}
			}
			want := []string{"started ubuntu-26.04-arm64"}
			if hold {
				want = append(want, "capture gap; worker bytes lost")
			}
			want = append(want, "exited 23")
			if string(stdout) != "\x00\xffA" || string(stderr) != "\xfe\x00B" || !reflect.DeepEqual(lifecycle, want) || string(history[0].Data) != want[0] || string(history[len(history)-1].Data) != "exited 23" || strings.Contains(warnings.String(), "incomplete") != hold {
				test.Fatalf("unexpected transcript: stdout=%x stderr=%x lifecycle=%v warnings=%q", stdout, stderr, lifecycle, warnings.String())
			}
		})
	}
}

func TestLoopbackWorkerProcess(test *testing.T) {
	files := os.Getenv("PULSE_TEST_FILES")
	switch os.Getenv("PULSE_TEST_CHILD") {
	case "worker":
		hostArguments := strings.Join(os.Args, " ")
		if !strings.Contains(hostArguments, "run with-lease") || !strings.Contains(hostArguments, "--lease-file - --jobdb http://jobdb.invalid/test --job-id job") || strings.Contains(hostArguments, "SENTINEL") || strings.Contains(strings.Join(os.Environ(), " "), "SENTINEL") {
			test.Fatal("protected lease invocation contract violated")
		}
		var pipe syscall.Stat_t
		if err := syscall.Fstat(0, &pipe); err != nil || pipe.Mode&syscall.S_IFMT != syscall.S_IFIFO {
			test.Fatal("lease stdin is not an anonymous pipe")
		}
		lease, err := io.ReadAll(os.Stdin)
		if err != nil || string(lease) != loopbackLease {
			test.Fatal("child did not receive exact lease bytes on stdin")
		}
		_, _ = os.Stdout.Write([]byte{0, 255, 'A'})
		child := exec.Command(os.Args[0], "-test.run=^TestLoopbackWorkerProcess$")
		child.Env = []string{"PULSE_TEST_CHILD=descendant", "PULSE_TEST_FILES=" + files, "PULSE_TEST_HOLD=" + os.Getenv("PULSE_TEST_HOLD"), fmt.Sprintf("PULSE_TEST_LEASE_PIPE=%d:%d", pipe.Dev, pipe.Ino), "GORACE=atexit_sleep_ms=0"}
		child.Stdout, child.Stderr = os.Stdout, os.Stderr
		if err := child.Start(); err != nil {
			test.Fatal(err)
		}
		awaitFixtureFile(test, filepath.Join(files, "descendant-checked"))
		if os.Getenv("PULSE_TEST_HOLD") == "false" {
			if err := child.Wait(); err != nil {
				test.Fatal(err)
			}
		} else {
			_ = child.Process.Release()
		}
		awaitFixtureFile(test, filepath.Join(files, "exit"))
		os.Exit(23)
	case "descendant":
		fds, err := os.ReadDir("/proc/self/fd")
		if err != nil {
			test.Fatal(err)
		}
		for _, fd := range fds {
			num, err := strconv.Atoi(fd.Name())
			if err != nil {
				test.Fatal(err)
			}
			var info syscall.Stat_t
			if syscall.Fstat(num, &info) == nil && fmt.Sprintf("%d:%d", info.Dev, info.Ino) == os.Getenv("PULSE_TEST_LEASE_PIPE") {
				test.Fatal("lease pipe leaked into a descendant")
			}
		}
		_, _ = os.Stderr.Write([]byte{254, 0, 'B'})
		if err := os.WriteFile(filepath.Join(files, "descendant-checked"), nil, 0600); err != nil {
			test.Fatal(err)
		}
		if os.Getenv("PULSE_TEST_HOLD") == "true" {
			time.Sleep(5 * time.Second)
			_, _ = os.Stdout.WriteString("too late to drain")
		}
		os.Exit(0)
	}
}

func awaitFixtureFile(test *testing.T, name string) {
	test.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := os.Stat(name); err == nil {
			return
		} else if !errors.Is(err, os.ErrNotExist) || time.Now().After(deadline) {
			test.Fatalf("fixture did not reach %s: %v", filepath.Base(name), err)
		}
		time.Sleep(5 * time.Millisecond)
	}
}
