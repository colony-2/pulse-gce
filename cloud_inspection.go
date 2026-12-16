package pulsegce

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	api "github.com/colony-2/pulse-provider-api"
)

var launchKeyPattern = regexp.MustCompile(`^[0-9a-f]{48}$`)
var viewPattern = regexp.MustCompile(`^projects/[a-z0-9-]+/locations/[a-z0-9-]+/buckets/[A-Za-z0-9_-]+/views/[A-Za-z0-9_-]+$`)
var serialRecord = regexp.MustCompile(`^PULSE_GCE_V1 ([0-9a-f]{48}) (handoff|start|failed|exit|gap)$`)

const serialLog = "serialconsole.googleapis.com%2Fserial_port_1_output"

type cloudBackend interface {
	cloudImageReader
	cloudInstances(context.Context, Scope) ([]restMachine, error)
	cloudSerial(context.Context, Scope, string, string) ([]serialEntry, error)
}

type CloudInspector struct {
	scope                   Scope
	owner, view, preemption string
	backend                 cloudBackend
}

func validInspectionScope(scope Scope, owner string) bool {
	return resourceName.MatchString(scope.Project) && numericID.MatchString(scope.ProjectNumber) && resourceName.MatchString(scope.Zone) && owner != ""
}

func restrictedView(view string) bool {
	return viewPattern.MatchString(view) && !strings.HasSuffix(view, "/_AllLogs") && !strings.HasSuffix(view, "/_Default")
}

func newCloudInspector(scope Scope, owner, view, preemption string, backend cloudBackend) (*CloudInspector, error) {
	if !validInspectionScope(scope, owner) || !restrictedView(view) || preemption != "" && (!restrictedView(preemption) || view == preemption) {
		return nil, errors.New("cloud inspection requires a worker scope and an explicit restricted serial log view")
	}
	return &CloudInspector{scope: scope, owner: owner, view: view, preemption: preemption, backend: backend}, nil
}

func (compute *RESTCompute) CloudInspector(scope Scope, owner, view, preemption string) (*CloudInspector, error) {
	return newCloudInspector(scope, owner, view, preemption, compute)
}

func (compute *RESTCompute) cloudInstances(ctx context.Context, scope Scope) ([]restMachine, error) {
	return readPages(ctx, func(ctx context.Context, token string) ([]restMachine, string, error) {
		var page struct {
			Items         []restMachine
			NextPageToken string
		}
		path := strings.TrimSuffix(zonal(scope, "instances", ""), "/")
		err := compute.request(ctx, http.MethodGet, pageURL(compute.endpoint+path, token), nil, &page)
		return page.Items, page.NextPageToken, err
	})
}

func (inspector *CloudInspector) List(ctx context.Context, request api.ListRequest) (api.ListResponse, error) {
	if request.PageSize < 0 || request.PageSize > 100 || len(request.PageToken) > 16384 || request.LaunchID != "" && !launchIDPattern.MatchString(request.LaunchID) {
		return api.ListResponse{}, errors.New("invalid list request")
	}
	items, err := inspector.backend.cloudInstances(ctx, inspector.scope)
	if err != nil {
		return api.ListResponse{}, err
	}
	result := api.ListResponse{Items: []api.Instance{}}
	group := groupScope(inspector.scope, inspector.owner)
	key := launchKey(inspector.scope, inspector.owner, request.LaunchID)
	prefix := group + ":" + key + ":"
	after := ""
	if request.PageToken != "" {
		var ok bool
		after, ok = strings.CutPrefix(request.PageToken, prefix)
		if !ok || !numericID.MatchString(after) {
			return api.ListResponse{}, errors.New("invalid instance page token")
		}
	}
	type identity struct{ name, id, key string }
	names, ids, keys := map[string]identity{}, map[string]identity{}, map[string]identity{}
	workers := []api.Instance{}
	for _, item := range items {
		if item.Labels["pulse-scope"] != group {
			continue
		}
		itemKey, challenge := item.Labels["pulse-launch-key"], item.Labels[attemptLabel]
		if !launchKeyPattern.MatchString(itemKey) || !noncePattern.MatchString(challenge) || !numericID.MatchString(item.ID) || item.Name != "pulse-w-"+challenge ||
			!cloudLink(item.SelfLink, zonal(inspector.scope, "instances", item.Name)) || !cloudLink(item.Zone, "/projects/"+inspector.scope.Project+"/zones/"+inspector.scope.Zone) {
			return api.ListResponse{}, errors.New("invalid worker identity in cloud inventory")
		}
		current := identity{name: item.Name, id: item.ID, key: itemKey}
		for _, prior := range []identity{names[item.Name], ids[item.ID], keys[itemKey]} {
			if prior != (identity{}) && prior != current {
				return api.ListResponse{}, errors.New("ambiguous worker identity in cloud inventory")
			}
		}
		if names[item.Name] == current {
			continue
		}
		names[item.Name], ids[item.ID], keys[itemKey] = current, current, current
		if item.ID <= after || request.LaunchID != "" && itemKey != key {
			continue
		}
		var created *time.Time
		if parsed, err := time.Parse(time.RFC3339Nano, item.CreationTimestamp); err == nil {
			created = &parsed
		}
		workers = append(workers, api.Instance{ID: item.ID, LaunchID: request.LaunchID, State: item.Status, Refs: []string{item.SelfLink, "launch-key:" + itemKey}, CreatedAt: created})
	}
	slices.SortFunc(workers, func(first, second api.Instance) int { return strings.Compare(first.ID, second.ID) })
	size := request.PageSize
	if size == 0 {
		size = 100
	}
	if len(workers) > size {
		result.NextPageToken = prefix + workers[size-1].ID
		workers = workers[:size]
	}
	result.Items = workers
	return result, nil
}

type serialEntry struct {
	LogName, InsertID, TextPayload string
	Timestamp                      time.Time
	Resource                       struct {
		Type   string
		Labels map[string]string
	}
}

func (compute *RESTCompute) cloudSerial(ctx context.Context, scope Scope, view, key string) ([]serialEntry, error) {
	if compute.logging == "" {
		return nil, errors.New("logging backend unavailable")
	}
	filter := fmt.Sprintf(`resource.type="gce_instance" AND resource.labels.project_id="%s" AND resource.labels.zone="%s" AND logName="projects/%s/logs/%s" AND textPayload:"PULSE_GCE_V1 %s "`, scope.Project, scope.Zone, scope.Project, serialLog, key)
	return readPages(ctx, func(ctx context.Context, token string) ([]serialEntry, string, error) {
		body := map[string]any{"resourceNames": []string{view}, "filter": filter, "orderBy": "timestamp asc", "pageSize": 100}
		if token != "" {
			body["pageToken"] = token
		}
		var page struct {
			Entries       []serialEntry
			NextPageToken string
		}
		err := compute.request(ctx, http.MethodPost, compute.logging+"/entries:list", body, &page)
		return page.Entries, page.NextPageToken, err
	})
}

func (inspector *CloudInspector) GetLaunchLog(ctx context.Context, request api.LaunchLogRequest) (api.LaunchLogResponse, error) {
	if !launchIDPattern.MatchString(request.LaunchID) || request.PageSize < 0 || request.PageSize > 100 || len(request.PageToken) > 16384 {
		return api.LaunchLogResponse{}, api.ErrLaunchLogInvalidRequest
	}
	key := launchKey(inspector.scope, inspector.owner, request.LaunchID)
	entries, err := inspector.backend.cloudSerial(ctx, inspector.scope, inspector.view, key)
	if err != nil {
		return api.LaunchLogResponse{}, err
	}
	visible, err := inspector.List(ctx, api.ListRequest{LaunchID: request.LaunchID})
	if err != nil {
		return api.LaunchLogResponse{}, err
	}
	instance := ""
	if len(visible.Items) == 1 {
		instance = visible.Items[0].ID
	}
	seen := map[string]bool{}
	var records []api.LaunchLogRecord
	checkpoints := []string{key + ":0"}
	for _, entry := range entries {
		labels := entry.Resource.Labels
		if entry.LogName != "projects/"+inspector.scope.Project+"/logs/"+serialLog || entry.Resource.Type != "gce_instance" || labels["project_id"] != inspector.scope.Project || labels["zone"] != inspector.scope.Zone || !numericID.MatchString(labels["instance_id"]) {
			continue
		}
		for index, line := range strings.Split(entry.TextPayload, "\n") {
			marker := serialRecord.FindStringSubmatch(strings.TrimSpace(line))
			if marker == nil || marker[1] != key {
				continue
			}
			if instance == "" {
				instance = labels["instance_id"]
			}
			if instance != labels["instance_id"] {
				return api.LaunchLogResponse{}, errors.New("ambiguous instance IDs for launch diagnostics")
			}
			if entry.InsertID == "" || entry.Timestamp.IsZero() {
				continue
			}
			identity := entry.Timestamp.Format(time.RFC3339Nano) + "\x00" + entry.InsertID + "\x00" + strconv.Itoa(index)
			if seen[identity] {
				continue
			}
			seen[identity] = true
			records = append(records, api.LaunchLogRecord{Sequence: uint64(len(records) + 1), Timestamp: entry.Timestamp, Source: api.LogSourceLaunch, Data: []byte(marker[2] + "\n")})
			digest := sha256.Sum256([]byte(checkpoints[len(checkpoints)-1] + "\x00" + instance + "\x00" + identity + "\x00" + marker[2]))
			checkpoints = append(checkpoints, fmt.Sprintf("%s:%x", key, digest))
		}
	}
	if instance == "" {
		return api.LaunchLogResponse{}, api.ErrLaunchLogNotFound
	}
	if backend, ok := inspector.backend.(*RESTCompute); ok && inspector.preemption != "" {
		attempt := Attempt{Scope: inspector.scope, InstanceID: instance}
		if len(visible.Items) == 1 && visible.Items[0].CreatedAt != nil {
			attempt.CreatedAt = *visible.Items[0].CreatedAt
		}
		preempted, observed, err := backend.preemptedIn(ctx, attempt, inspector.preemption)
		if err != nil {
			return api.LaunchLogResponse{}, err
		}
		if preempted {
			records = append(records, api.LaunchLogRecord{Sequence: uint64(len(records) + 1), Timestamp: observed, Source: api.LogSourceLaunch, Data: []byte("GCE reported preemption\n")})
			digest := sha256.Sum256([]byte(checkpoints[len(checkpoints)-1] + "\x00" + instance + "\x00preempted\x00" + observed.Format(time.RFC3339Nano)))
			checkpoints = append(checkpoints, fmt.Sprintf("%s:%x", key, digest))
		}
	}
	start := 0
	if request.PageToken != "" {
		start = slices.Index(checkpoints, request.PageToken)
		if start < 0 {
			return api.LaunchLogResponse{}, api.ErrLaunchLogCursor
		}
	}
	size := request.PageSize
	if size == 0 {
		size = 100
	}
	end := min(start+size, len(records))
	return api.LaunchLogResponse{Records: append([]api.LaunchLogRecord{}, records[start:end]...), NextPageToken: checkpoints[end], HasMore: end < len(records), Incomplete: true}, nil
}

func (provider *Provider) cloudListen(options api.ListenOptions, results []api.Submission) api.LogSubscription {
	return provider.subscribe(options, cloudListenerLaunches(results))
}

func cloudListenerLaunches(results []api.Submission) []listenerLaunch {
	launches := make([]listenerLaunch, 0, len(results))
	for _, result := range results {
		launches = append(launches, listenerLaunch{id: result.LaunchID, tracked: result.Status == api.Accepted || result.Status == api.Unknown})
	}
	return launches
}
