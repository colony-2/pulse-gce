package pulsegce

import (
	"bytes"
	"context"
	"errors"
	"testing"
	"time"

	api "github.com/colony-2/pulse-provider-api"
)

func createTranscript(test *testing.T, store *Store, id string, doExit bool) {
	test.Helper()
	ctx := context.Background()
	now := store.now()
	allowed, err := store.reserve(ctx, Attempt{LaunchID: id, CreatedAt: now, RedeemedAt: now, Image: fakeImage(Profiles()[0], BundledCommit)}, 100)
	if err != nil || !allowed {
		test.Fatalf("reserve %v %v", allowed, err)
	}
	result := []GuestRecord{{Sequence: 1, Timestamp: now, Kind: "start"}, {Sequence: 2, Timestamp: now, Kind: "stdout", Data: bytes.Repeat([]byte{0, 255}, 128)}, {Sequence: 3, Timestamp: now, Kind: "stderr", Data: []byte("second")}}
	if doExit {
		zero := 0
		result = append(result, GuestRecord{Sequence: 4, Timestamp: now, Kind: "exit", ExitCode: &zero})
	}
	for _, record := range result {
		if err := store.appendGuest(ctx, id, record); err != nil {
			test.Fatal(err)
		}
	}
}

func TestRetentionAndPressureCheckpoints(test *testing.T) {
	ctx := context.Background()
	clock := time.Now().UTC()
	store := openTestStore(test, StoreOptions{Now: func() time.Time { return clock }})
	createTranscript(test, store, "old", true)
	start := clock
	first, _, _, err := store.LogPage(ctx, api.LaunchLogRequest{LaunchID: "old", PageSize: 1})
	if err != nil || !first.Finalized {
		test.Fatalf("initial page %+v %v", first, err)
	}
	clock = start.Add(72*time.Hour - time.Nanosecond)
	if err := store.Sweep(ctx); err != nil {
		test.Fatal(err)
	}
	if _, _, _, err := store.LogPage(ctx, api.LaunchLogRequest{LaunchID: "old", PageToken: first.NextPageToken}); err != nil {
		test.Fatalf("72h floor violated: %v", err)
	}
	clock = start.Add(72 * time.Hour)
	if err := store.Sweep(ctx); err != nil {
		test.Fatal(err)
	}
	if _, _, _, err := store.LogPage(ctx, api.LaunchLogRequest{LaunchID: "old", PageToken: "invalid"}); !errors.Is(err, api.ErrLaunchLogNotFound) {
		test.Fatalf("expiry precedence %v", err)
	}
	createTranscript(test, store, "pressure", true)
	page, _, _, err := store.LogPage(ctx, api.LaunchLogRequest{LaunchID: "pressure", PageSize: 1})
	if err != nil {
		test.Fatal(err)
	}
	store.logBytes = 175
	if err := store.Sweep(ctx); err != nil {
		test.Fatal(err)
	}
	if _, _, _, err := store.LogPage(ctx, api.LaunchLogRequest{LaunchID: "pressure", PageToken: page.NextPageToken}); !errors.Is(err, api.ErrLaunchLogCursor) {
		test.Fatalf("evicted checkpoint: %v", err)
	}
	retained, entries, pruned, err := store.LogPage(ctx, api.LaunchLogRequest{LaunchID: "pressure"})
	if err != nil || !retained.Incomplete || len(entries) != 2 || entries[0].Sequence != 3 || pruned != 256 || entries[0].WorkerOffset != 256 {
		test.Fatalf("incorrect surviving records %+v %+v %d %v", retained, entries, pruned, err)
	}
	store.logBytes = 0
	if err := store.Sweep(ctx); err != nil {
		test.Fatal(err)
	}
	if _, _, _, err := store.LogPage(ctx, api.LaunchLogRequest{LaunchID: "pressure"}); !errors.Is(err, api.ErrLaunchLogNotFound) {
		test.Fatalf("whole eviction: %v", err)
	}
	if _, err := store.Attempt(ctx, "pressure"); err != nil {
		test.Fatal("eviction discarded attempt fence", err)
	}
	createTranscript(test, store, "active", false)
	live, active, _, err := store.LogPage(ctx, api.LaunchLogRequest{LaunchID: "active"})
	if err != nil || live.Finalized || !live.Incomplete || len(active) != 2 || !bytes.Contains(active[1].Data, []byte("capture gap")) {
		test.Fatalf("active log lost lifecycle records %+v %+v %v", live, active, err)
	}
}
