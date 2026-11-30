package pulsegce

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2/google"
)

const computeEndpoint = "https://compute.googleapis.com/compute/v1"
const cloudScope = "https://www.googleapis.com/auth/cloud-platform"
const loggingEndpoint = "https://logging.googleapis.com/v2"
const attemptLabel = "pulse-attempt"

type RESTCompute struct {
	client   *http.Client
	endpoint string
	logging  string
}

func NewADCCompute(ctx context.Context) (*RESTCompute, error) {
	client, err := google.DefaultClient(ctx, cloudScope)
	if err != nil {
		return nil, errors.New("application default credentials unavailable")
	}
	return &RESTCompute{client: client, endpoint: computeEndpoint, logging: loggingEndpoint}, nil
}

func NewLoopbackCompute(client *http.Client, endpoint string) (*RESTCompute, error) {
	base, err := url.Parse(endpoint)
	if err != nil || base.User != nil || base.RawQuery != "" || base.Fragment != "" || (base.Scheme != "http" && base.Scheme != "https") || !oneOf(base.Hostname(), "127.0.0.1", "::1", "localhost") {
		return nil, errors.New("test Compute endpoint must be loopback")
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	copy := *client
	copy.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &RESTCompute{client: &copy, endpoint: strings.TrimRight(endpoint, "/")}, nil
}

func oneOf(value string, options ...string) bool {
	for _, option := range options {
		if value == option {
			return true
		}
	}
	return false
}
func zonal(scope Scope, collection, name string) string {
	return "/projects/" + url.PathEscape(scope.Project) + "/zones/" + url.PathEscape(scope.Zone) + "/" + collection + "/" + url.PathEscape(name)
}
func global(project, collection, name string) string {
	return "/projects/" + url.PathEscape(project) + "/global/" + collection + "/" + url.PathEscape(name)
}

func (compute *RESTCompute) request(ctx context.Context, method, target string, payload, result any) error {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	var body io.Reader
	if payload != nil {
		data, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return err
	}
	request.GetBody = nil
	if payload != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := compute.client.Do(request)
	if err != nil {
		return fmt.Errorf("compute or logging request failed: %w", ctxError(ctx, err))
	}
	defer response.Body.Close()
	if response.StatusCode == http.StatusNotFound {
		return ErrResourceNotFound
	}
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return fmt.Errorf("cloud API returned HTTP %d", response.StatusCode)
	}
	if result == nil {
		_, err = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
		return err
	}
	if err := json.NewDecoder(io.LimitReader(response.Body, 4<<20)).Decode(result); err != nil {
		return errors.New("invalid cloud API response")
	}
	return nil
}

func ctxError(ctx context.Context, fallback error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fallback
}

type restOperation struct {
	Name      string `json:"name"`
	Status    string `json:"status"`
	TargetID  string `json:"targetId"`
	HTTPError int    `json:"httpErrorStatusCode"`
	Error     struct {
		Errors []struct {
			Code string `json:"code"`
		} `json:"errors"`
	} `json:"error"`
}

func (operation restOperation) operation() Operation {
	result := Operation{Name: operation.Name, TargetID: operation.TargetID, Done: operation.Status == "DONE", Failed: operation.HTTPError != 0 || len(operation.Error.Errors) > 0}
	if result.Done && result.Failed {
		for _, entry := range operation.Error.Errors {
			if oneOf(entry.Code, "ZONE_RESOURCE_POOL_EXHAUSTED", "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS", "RESOURCE_POOL_EXHAUSTED", "SPOT_VM_RESOURCE_POOL_EXHAUSTED") {
				result.Exhausted = true
			}
		}
	}
	return result
}

func imageURL(ref ImageRef) string { return "projects/" + ref.Project + "/global/images/" + ref.Name }

type metadataItem struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

func workerRequest(spec InstanceSpec) map[string]any {
	attempt := spec.Attempt
	scope := attempt.Scope
	return instanceRequest(attempt.VM, attempt.Image.Profile, scope, attempt.Image.Image, true, attempt.Challenge, spec.MaxRun, []metadataItem{
		{"pulse-launch", attempt.LaunchID}, {"pulse-challenge", attempt.Challenge}, {"pulse-endpoint", spec.Endpoint},
		{"pulse-watchdog-seconds", strconv.FormatInt(max(1, int64(spec.MaxRun/time.Second)-120), 10)},
	})
}

func instanceRequest(name string, profile Profile, scope Scope, source ImageRef, autoDelete bool, challenge string, maxRun time.Duration, metadata []metadataItem) map[string]any {
	seconds := strconv.FormatInt(int64(maxRun/time.Second), 10)
	return map[string]any{
		"name": name, "machineType": "zones/" + scope.Zone + "/machineTypes/" + profile.Machine,
		"labels": map[string]string{attemptLabel: challenge},
		"disks": []any{map[string]any{"boot": true, "autoDelete": autoDelete, "type": "PERSISTENT", "mode": "READ_WRITE", "initializeParams": map[string]any{
			"diskName": name, "sourceImage": imageURL(source), "diskType": "zones/" + scope.Zone + "/diskTypes/hyperdisk-balanced", "diskSizeGb": strconv.FormatInt(profile.DiskGiB, 10), "labels": map[string]string{attemptLabel: challenge},
		}}},
		"networkInterfaces": []any{map[string]any{"subnetwork": scope.Subnet, "nicType": "GVNIC"}},
		"scheduling":        map[string]any{"provisioningModel": "SPOT", "instanceTerminationAction": "DELETE", "automaticRestart": false, "onHostMaintenance": "TERMINATE", "maxRunDuration": map[string]string{"seconds": seconds}},
		"serviceAccounts":   []any{map[string]any{"email": scope.GuestAccount, "scopes": []string{}}},
		"metadata":          map[string]any{"items": append(metadata, metadataItem{"block-project-ssh-keys", "TRUE"}, metadataItem{"enable-oslogin", "TRUE"})},
	}
}

func (compute *RESTCompute) Insert(ctx context.Context, spec InstanceSpec) (Operation, error) {
	return compute.insert(ctx, spec.Attempt.Scope, spec.Attempt.RequestID, workerRequest(spec))
}
func (compute *RESTCompute) insert(ctx context.Context, scope Scope, requestID string, body map[string]any) (Operation, error) {
	var result restOperation
	err := compute.request(ctx, http.MethodPost, compute.endpoint+strings.TrimSuffix(zonal(scope, "instances", ""), "/")+"?requestId="+url.QueryEscape(requestID), body, &result)
	return result.operation(), err
}
func (compute *RESTCompute) Operation(ctx context.Context, scope Scope, name string) (Operation, error) {
	var result restOperation
	err := compute.request(ctx, http.MethodGet, compute.endpoint+zonal(scope, "operations", name), nil, &result)
	return result.operation(), err
}

type restMachine struct {
	ID     string            `json:"id"`
	Status string            `json:"status"`
	Labels map[string]string `json:"labels"`
	Disks  []struct {
		Boot       bool   `json:"boot"`
		AutoDelete bool   `json:"autoDelete"`
		Source     string `json:"source"`
	} `json:"disks"`
	Metadata struct {
		Items []metadataItem `json:"items"`
	} `json:"metadata"`
}

func (compute *RESTCompute) getMachine(ctx context.Context, scope Scope, name string) (restMachine, error) {
	var result restMachine
	err := compute.request(ctx, http.MethodGet, compute.endpoint+zonal(scope, "instances", name), nil, &result)
	return result, err
}
func (compute *RESTCompute) Instance(ctx context.Context, scope Scope, name string) (Machine, error) {
	result, err := compute.getMachine(ctx, scope, name)
	machine := Machine{ID: result.ID, Challenge: result.Labels[attemptLabel], Status: result.Status, ObservedAt: time.Now()}
	diskPath := zonal(scope, "disks", name)
	bootCount := 0
	for _, disk := range result.Disks {
		matches := oneOf(disk.Source, diskPath, strings.TrimPrefix(diskPath, "/"), "/compute/v1"+diskPath,
			compute.endpoint+diskPath, computeEndpoint+diskPath, "https://www.googleapis.com/compute/v1"+diskPath,
			"zones/"+scope.Zone+"/disks/"+name)
		if disk.Boot {
			bootCount++
			if matches {
				machine.BootDisk = name
			}
		}
		machine.OtherAutoDelete = machine.OtherAutoDelete || disk.AutoDelete && !(disk.Boot && matches)
	}
	if bootCount != 1 {
		machine.BootDisk = ""
	}
	return machine, err
}
func (compute *RESTCompute) Disk(ctx context.Context, scope Scope, name string) (Disk, error) {
	var result struct {
		ID, SourceImageID string
		Labels            map[string]string
	}
	err := compute.request(ctx, http.MethodGet, compute.endpoint+zonal(scope, "disks", name), nil, &result)
	return Disk{ID: result.ID, SourceImageID: result.SourceImageID, Challenge: result.Labels[attemptLabel]}, err
}
func (compute *RESTCompute) DeleteInstance(ctx context.Context, scope Scope, name string) error {
	return compute.request(ctx, http.MethodDelete, compute.endpoint+zonal(scope, "instances", name), nil, nil)
}
func (compute *RESTCompute) DeleteDisk(ctx context.Context, scope Scope, name string) error {
	return compute.request(ctx, http.MethodDelete, compute.endpoint+zonal(scope, "disks", name), nil, nil)
}

func (compute *RESTCompute) Preempted(ctx context.Context, attempt Attempt) (bool, error) {
	if compute.logging == "" || !numericID.MatchString(attempt.InstanceID) {
		return false, nil
	}
	project := attempt.Scope.Project
	filter := fmt.Sprintf(`logName="projects/%s/logs/cloudaudit.googleapis.com%%2Fsystem_event" AND protoPayload.methodName="compute.instances.preempted" AND resource.type="gce_instance" AND resource.labels.project_id="%s" AND resource.labels.zone="%s" AND resource.labels.instance_id="%s" AND timestamp>="%s"`, project, project, attempt.Scope.Zone, attempt.InstanceID, attempt.CreatedAt.Format(time.RFC3339Nano))
	payload := map[string]any{"resourceNames": []string{"projects/" + project}, "filter": filter, "pageSize": 10}
	for range 10 {
		var result struct {
			NextPageToken string
			Entries       []struct {
				LogName  string
				Resource struct {
					Type   string
					Labels map[string]string
				}
				ProtoPayload struct{ MethodName string }
			}
		}
		if err := compute.request(ctx, http.MethodPost, compute.logging+"/entries:list", payload, &result); err != nil {
			return false, err
		}
		for _, entry := range result.Entries {
			labels := entry.Resource.Labels
			if entry.LogName == "projects/"+project+"/logs/cloudaudit.googleapis.com%2Fsystem_event" && entry.ProtoPayload.MethodName == "compute.instances.preempted" && entry.Resource.Type == "gce_instance" && labels["project_id"] == project && labels["zone"] == attempt.Scope.Zone && labels["instance_id"] == attempt.InstanceID {
				return true, nil
			}
		}
		if result.NextPageToken == "" {
			return false, nil
		}
		payload["pageToken"] = result.NextPageToken
	}
	return false, nil
}
