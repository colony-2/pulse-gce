package pulsegce

import (
	"context"
	"net/http"
	"os/exec"
	"testing"
	"time"
)

func NewLoopbackWorkerForTest(test *testing.T, endpoint string) (*Provider, *Store, string) {
	test.Helper()
	store := openTestStore(test, StoreOptions{})
	activateTestCatalog(test, store)
	config := configForTest()
	config.GuestEndpoint = endpoint
	provider, err := New(config, store, &fakeCompute{})
	if err != nil {
		test.Fatal(err)
	}
	test.Cleanup(provider.Close)
	return provider, store, store.directory
}

func RunLoopbackGuestForTest(ctx context.Context, attempt Attempt, base string, metadata, endpoint *http.Client, command func(context.Context, []string) *exec.Cmd, drain time.Duration) error {
	control := &guest{id: attempt.LaunchID, challenge: attempt.Challenge, base: base, metadata: metadata, endpoint: endpoint}
	lease, err := control.acquire(ctx)
	if err != nil {
		return err
	}
	return control.executeLease(ctx, lease, command, drain)
}
