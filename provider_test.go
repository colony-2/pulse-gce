package pulsegce

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

var testScope = Scope{Project: "pulse-test", ProjectNumber: "1001", Zone: "us-central1-a", GuestAccount: "pulse-guest@pulse-test.iam.gserviceaccount.com"}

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

type verifyFunc func(context.Context, string, string) (GuestIdentity, error)

func (verify verifyFunc) Verify(ctx context.Context, token, audience string) (GuestIdentity, error) {
	return verify(ctx, token, audience)
}
