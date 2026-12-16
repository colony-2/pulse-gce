package pulsegce

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	api "github.com/colony-2/pulse-provider-api"
)

func TestCloudInspectionFreshAndRetained(test *testing.T) {
	const serialView = "projects/log-test/locations/global/buckets/workers/views/pulse-serial"
	const preemptionView = "projects/log-test/locations/global/buckets/workers/views/pulse-preemption"
	const launch = "launch-from-pulse"
	key := launchKey(cloudTestScope, "test", launch)
	group := groupScope(cloudTestScope, "test")
	date := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	worker := func(id, challenge, launchKey string) restMachine {
		name := "pulse-w-" + challenge
		return restMachine{ID: id, Name: name, Status: "RUNNING", Zone: "projects/worker-test/zones/us-central1-a", SelfLink: strings.TrimPrefix(zonal(cloudTestScope, "instances", name), "/"), CreationTimestamp: date.Format(time.RFC3339), Labels: map[string]string{attemptLabel: challenge, "pulse-scope": group, "pulse-launch-key": launchKey}}
	}
	first := worker("100", strings.Repeat("a", 32), key)
	second := worker("200", strings.Repeat("b", 32), launchKey(cloudTestScope, "test", "other"))
	conflict := worker("300", strings.Repeat("c", 32), key)
	foreign := worker("400", strings.Repeat("d", 32), key)
	foreign.Labels["pulse-scope"] = "other"
	var mu sync.Mutex
	mode := "visible"
	setMode := func(value string) { mu.Lock(); defer mu.Unlock(); mode = value }
	compute := testREST(test, func(writer http.ResponseWriter, request *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		write := func(value any) { _ = json.NewEncoder(writer).Encode(value) }
		switch {
		case request.Method == http.MethodGet && request.URL.Path == "/projects/worker-test/zones/us-central1-a/instances":
			if mode == "denied" {
				writer.WriteHeader(403)
				return
			}
			if mode == "deleted" || mode == "ambiguous-logs" || mode == "expired" {
				write(map[string]any{"items": []restMachine{second}})
				return
			}
			if request.URL.Query().Get("pageToken") == "" {
				write(map[string]any{"items": []restMachine{second, foreign}, "nextPageToken": "next"})
				return
			}
			if mode == "partial" {
				writer.WriteHeader(503)
				return
			}
			items := []restMachine{first}
			if mode == "ambiguous-inventory" {
				items = append(items, conflict)
			}
			write(map[string]any{"items": items})
		case request.Method == http.MethodPost && request.URL.Path == "/entries:list":
			var body struct {
				ResourceNames     []string
				Filter, PageToken string
			}
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil || len(body.ResourceNames) != 1 {
				test.Errorf("invalid logging request: %+v %v", body, err)
				return
			}
			if body.ResourceNames[0] == preemptionView {
				if !strings.Contains(body.Filter, `resource.labels.instance_id="100"`) {
					test.Errorf("preemption query lacks exact VM: %+v", body)
				}
				write(map[string]any{"entries": []any{map[string]any{
					"logName": "projects/worker-test/logs/cloudaudit.googleapis.com%2Fsystem_event", "timestamp": date.Add(time.Minute),
					"resource":     map[string]any{"type": "gce_instance", "labels": map[string]string{"project_id": cloudTestScope.Project, "zone": cloudTestScope.Zone, "instance_id": "100"}},
					"protoPayload": map[string]string{"methodName": "compute.instances.preempted"},
				}}})
				return
			}
			if body.ResourceNames[0] != serialView || !strings.Contains(body.Filter, key) || !strings.Contains(body.Filter, serialLog) {
				test.Errorf("out-of-scope log query: %+v", body)
			}
			if mode == "initial" || mode == "expired" {
				write(map[string]any{"entries": []serialEntry{}})
				return
			}
			entry := func(id, project, marker, insertID string) serialEntry {
				record := serialEntry{LogName: "projects/" + project + "/logs/" + serialLog, TextPayload: marker, InsertID: insertID, Timestamp: date}
				record.Resource.Type = "gce_instance"
				record.Resource.Labels = map[string]string{"project_id": project, "zone": cloudTestScope.Zone, "instance_id": id}
				return record
			}
			if body.PageToken == "" {
				write(map[string]any{"entries": []serialEntry{entry("999", "foreign-test", "PULSE_GCE_V1 "+key+" exit", "foreign"), entry("100", cloudTestScope.Project, "unredacted sentinel\nPULSE_GCE_V1 "+key+" handoff\nPULSE_GCE_V1 "+key+" exit SECRET", "handoff")}, "nextPageToken": "next"})
				return
			}
			id := "100"
			if mode == "ambiguous-logs" {
				id = "200"
			}
			write(map[string]any{"entries": []serialEntry{entry(id, cloudTestScope.Project, "PULSE_GCE_V1 "+key+" exit", "exit")}})
		default:
			test.Errorf("inspection must only use read-only APIs: %s %s", request.Method, request.URL)
			writer.WriteHeader(500)
		}
	})
	ctx := context.Background()
	inspector, err := compute.CloudInspector(cloudTestScope, "test", serialView, "")
	if err != nil {
		test.Fatal(err)
	}
	list, err := inspector.List(ctx, api.ListRequest{PageSize: 1})
	if err != nil || len(list.Items) != 1 || list.Items[0].ID != "100" || list.NextPageToken == "" {
		test.Fatalf("list page one: %+v %v", list, err)
	}
	list, err = inspector.List(ctx, api.ListRequest{PageToken: list.NextPageToken})
	if err != nil || len(list.Items) != 1 || list.Items[0].ID != "200" || list.NextPageToken != "" {
		test.Fatalf("list page two: %+v %v", list, err)
	}
	query := api.LaunchLogRequest{LaunchID: launch, PageSize: 1}
	setMode("initial")
	page, err := inspector.GetLaunchLog(ctx, query)
	if err != nil || !page.Incomplete || page.Finalized || len(page.Records) != 0 || page.NextPageToken == "" {
		test.Fatalf("missing serial: %+v %v", page, err)
	}
	setMode("visible")
	query.PageToken = page.NextPageToken
	page, err = inspector.GetLaunchLog(ctx, query)
	if err != nil || !page.HasMore || len(page.Records) != 1 || string(page.Records[0].Data) != "handoff\n" {
		test.Fatalf("scoped log: %+v %v", page, err)
	}
	query.PageToken = page.NextPageToken
	setMode("deleted")
	fresh, err := compute.CloudInspector(cloudTestScope, "test", serialView, preemptionView)
	if err != nil {
		test.Fatal(err)
	}
	query.PageSize = 100
	page, err = fresh.GetLaunchLog(ctx, query)
	if err != nil || !page.Incomplete || page.Finalized || page.HasMore || len(page.Records) != 2 || string(page.Records[0].Data) != "exit\n" || string(page.Records[1].Data) != "GCE reported preemption\n" || page.Records[1].Timestamp.IsZero() {
		test.Fatalf("retained log: %+v %v", page, err)
	}
	for _, mode := range []string{"ambiguous-logs", "ambiguous-inventory", "partial", "denied", "expired"} {
		setMode(mode)
		_, err := fresh.GetLaunchLog(ctx, query)
		if err == nil || mode == "expired" && !errors.Is(err, api.ErrLaunchLogNotFound) {
			test.Fatalf("mode %s failed open: %v", mode, err)
		}
	}
}
