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
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/oauth2"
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
	source, err := adcTokenSource(ctx)
	if err != nil {
		return nil, errors.New("application default credentials unavailable")
	}
	return &RESTCompute{client: computeClient(oauth2.NewClient(ctx, source)), endpoint: computeEndpoint, logging: loggingEndpoint}, nil
}

func adcTokenSource(ctx context.Context) (oauth2.TokenSource, error) {
	if os.Getenv("GOOGLE_APPLICATION_CREDENTIALS") == "" {
		if home, err := os.UserHomeDir(); err == nil {
			path := filepath.Join(home, ".config", "gcloud", "application_default_credentials.json")
			if _, err := os.Lstat(path); !errors.Is(err, os.ErrNotExist) {
				if err != nil {
					return nil, err
				}
				data, err := os.ReadFile(path)
				if err != nil {
					return nil, err
				}
				credentials, err := google.CredentialsFromJSON(ctx, data, cloudScope)
				if err != nil {
					return nil, err
				}
				return credentials.TokenSource, nil
			}
		}
	}
	return google.DefaultTokenSource(ctx, cloudScope)
}

func NewLoopbackCompute(client *http.Client, endpoint string) (*RESTCompute, error) {
	base, err := url.Parse(endpoint)
	if err != nil || base.User != nil || base.RawQuery != "" || base.Fragment != "" || (base.Scheme != "http" && base.Scheme != "https") || !oneOf(base.Hostname(), "127.0.0.1", "::1", "localhost") {
		return nil, errors.New("test Compute endpoint must be loopback")
	}
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &RESTCompute{client: computeClient(client), endpoint: strings.TrimRight(endpoint, "/")}, nil
}

func computeClient(client *http.Client) *http.Client {
	clone := *client
	clone.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	if authenticated, ok := client.Transport.(*oauth2.Transport); ok {
		clone.Transport = &oauth2.Transport{Source: authenticated.Source, Base: cutoffTransport{base: authenticated.Base}}
	} else {
		clone.Transport = cutoffTransport{base: client.Transport}
	}
	return &clone
}

type cutoffTransport struct{ base http.RoundTripper }

func (transport cutoffTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	if err := requestContextErr(request.Context()); err != nil {
		if request.Body != nil {
			_ = request.Body.Close()
		}
		return nil, err
	}
	if transport.base == nil {
		return http.DefaultTransport.RoundTrip(request)
	}
	return transport.base.RoundTrip(request)
}

func requestContextErr(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline, ok := ctx.Deadline(); ok && !time.Now().Before(deadline) {
		return context.DeadlineExceeded
	}
	return nil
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
	if err := requestContextErr(ctx); err != nil {
		return err
	}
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
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		var wire struct {
			Error struct {
				Details []cloudErrorInfo `json:"details"`
			} `json:"error"`
		}
		_ = json.NewDecoder(io.LimitReader(response.Body, 64<<10)).Decode(&wire)
		return &cloudHTTPError{status: response.StatusCode, source: missingSource(wire.Error.Details), capacity: len(wire.Error.Details) == 1 && oneOf(wire.Error.Details[0].Reason, "QUOTA_EXCEEDED", "ZONE_RESOURCE_POOL_EXHAUSTED") && wire.Error.Details[0].Domain == "compute.googleapis.com"}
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
	Name              string `json:"name"`
	Status            string `json:"status"`
	TargetID          string `json:"targetId"`
	TargetLink        string `json:"targetLink"`
	Zone              string `json:"zone"`
	ClientOperationID string `json:"clientOperationId"`
	HTTPError         int    `json:"httpErrorStatusCode"`
	Error             struct {
		Errors []struct {
			Code    string `json:"code"`
			Details []struct {
				Info cloudErrorInfo `json:"errorInfo"`
			} `json:"errorDetails"`
		} `json:"errors"`
	} `json:"error"`
}

func (operation restOperation) operation() Operation {
	result := Operation{Name: operation.Name, TargetID: operation.TargetID, TargetLink: operation.TargetLink, Zone: operation.Zone, ClientOperationID: operation.ClientOperationID, Done: operation.Status == "DONE", Failed: operation.HTTPError != 0 || len(operation.Error.Errors) > 0}
	if result.Done && result.Failed {
		if len(operation.Error.Errors) == 1 && len(operation.Error.Errors[0].Details) == 1 {
			result.SourceMissing = missingSource([]cloudErrorInfo{operation.Error.Errors[0].Details[0].Info})
		}
		for _, entry := range operation.Error.Errors {
			if oneOf(entry.Code, "ZONE_RESOURCE_POOL_EXHAUSTED", "ZONE_RESOURCE_POOL_EXHAUSTED_WITH_DETAILS", "RESOURCE_POOL_EXHAUSTED", "SPOT_VM_RESOURCE_POOL_EXHAUSTED", "QUOTA_EXCEEDED") {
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
	metadata := []metadataItem{
		{"pulse-launch", spec.Correlation}, {"pulse-challenge", attempt.Challenge}, {"pulse-endpoint", spec.Endpoint},
		{"serial-port-logging-enable", "true"}, {"serial-port-enable", "FALSE"},
		{"pulse-watchdog-seconds", strconv.FormatInt(max(1, int64(spec.MaxRun/time.Second)-120), 10)},
	}
	body := instanceRequest(attempt.VM, attempt.Image.Profile, scope, attempt.Image.Image, true, attempt.Challenge, spec.MaxRun, metadata)
	labels := body["labels"].(map[string]string)
	labels["pulse-scope"] = groupScope(scope, attempt.Owner)
	labels["pulse-launch-key"] = spec.Correlation
	return body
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
	Name, SelfLink, Zone, CreationTimestamp string
	ID                                      string            `json:"id"`
	Status                                  string            `json:"status"`
	Labels                                  map[string]string `json:"labels"`
	Disks                                   []struct {
		Boot       bool   `json:"boot"`
		AutoDelete bool   `json:"autoDelete"`
		Source     string `json:"source"`
	} `json:"disks"`
	Metadata struct {
		Fingerprint string         `json:"fingerprint"`
		Items       []metadataItem `json:"items"`
	} `json:"metadata"`
	ServiceAccounts []struct {
		Email  string   `json:"email"`
		Scopes []string `json:"scopes"`
	} `json:"serviceAccounts"`
}

type cloudHTTPError struct {
	status   int
	source   string
	capacity bool
}

func capacityRejected(err error) bool {
	var wire *cloudHTTPError
	return errors.As(err, &wire) && wire.capacity && definitiveInsertRejection(err)
}

func (err *cloudHTTPError) Error() string {
	return fmt.Sprintf("cloud API returned HTTP %d", err.status)
}
func (err *cloudHTTPError) Is(target error) bool {
	return err.status == http.StatusNotFound && target == ErrResourceNotFound
}

type cloudErrorInfo struct {
	Reason, Domain string
	Metadata       map[string]string
}

func missingSource(details []cloudErrorInfo) string {
	if len(details) == 1 && details[0].Reason == "SOURCE_IMAGE_NOT_FOUND" && details[0].Domain == "compute.googleapis.com" {
		return details[0].Metadata["resource"]
	}
	return ""
}

func sourceRejected(err error, image ImageRef) bool {
	var wire *cloudHTTPError
	return errors.As(err, &wire) && (wire.status == 400 || wire.status == 404) && cloudLink(wire.source, global(image.Project, "images", image.Name))
}

func definitiveInsertRejection(err error) bool {
	var wire *cloudHTTPError
	if !errors.As(err, &wire) {
		return false
	}
	switch wire.status {
	case 400, 401, 403, 404, 429:
		return true
	}
	return false
}

func cloudLink(link, path string) bool {
	return oneOf(link, strings.TrimPrefix(path, "/"), computeEndpoint+path, "https://www.googleapis.com/compute/v1"+path)
}

func matchesCloudOperation(operation Operation, attempt Attempt) bool {
	return cloudLink(operation.TargetLink, zonal(attempt.Scope, "instances", attempt.VM)) &&
		cloudLink(operation.Zone, "/projects/"+attempt.Scope.Project+"/zones/"+attempt.Scope.Zone) &&
		(operation.ClientOperationID == "" || operation.ClientOperationID == attempt.RequestID)
}

func (compute *RESTCompute) getMachine(ctx context.Context, scope Scope, name string) (restMachine, error) {
	var result restMachine
	err := compute.request(ctx, http.MethodGet, compute.endpoint+zonal(scope, "instances", name), nil, &result)
	return result, err
}
func (compute *RESTCompute) Instance(ctx context.Context, scope Scope, name string) (Machine, error) {
	result, err := compute.getMachine(ctx, scope, name)
	return compute.machine(result, scope, name), err
}

func (compute *RESTCompute) machine(result restMachine, scope Scope, name string) Machine {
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
	return machine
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

func (compute *RESTCompute) preemptedIn(ctx context.Context, attempt Attempt, view string) (bool, time.Time, error) {
	if compute.logging == "" || !numericID.MatchString(attempt.InstanceID) {
		return false, time.Time{}, nil
	}
	project := attempt.Scope.Project
	filter := fmt.Sprintf(`logName="projects/%s/logs/cloudaudit.googleapis.com%%2Fsystem_event" AND protoPayload.methodName="compute.instances.preempted" AND resource.type="gce_instance" AND resource.labels.project_id="%s" AND resource.labels.zone="%s" AND resource.labels.instance_id="%s"`, project, project, attempt.Scope.Zone, attempt.InstanceID)
	if !attempt.CreatedAt.IsZero() {
		filter += fmt.Sprintf(` AND timestamp>="%s"`, attempt.CreatedAt.Format(time.RFC3339Nano))
	}
	payload := map[string]any{"resourceNames": []string{view}, "filter": filter, "pageSize": 10}
	for range 10 {
		var result struct {
			NextPageToken string
			Entries       []struct {
				LogName   string
				Timestamp time.Time
				Resource  struct {
					Type   string
					Labels map[string]string
				}
				ProtoPayload struct{ MethodName string }
			}
		}
		if err := compute.request(ctx, http.MethodPost, compute.logging+"/entries:list", payload, &result); err != nil {
			return false, time.Time{}, err
		}
		for _, entry := range result.Entries {
			labels := entry.Resource.Labels
			if entry.LogName == "projects/"+project+"/logs/cloudaudit.googleapis.com%2Fsystem_event" && entry.ProtoPayload.MethodName == "compute.instances.preempted" && entry.Resource.Type == "gce_instance" && labels["project_id"] == project && labels["zone"] == attempt.Scope.Zone && labels["instance_id"] == attempt.InstanceID {
				if entry.Timestamp.IsZero() || entry.Timestamp.Before(attempt.CreatedAt) {
					continue
				}
				return true, entry.Timestamp, nil
			}
		}
		if result.NextPageToken == "" {
			return false, time.Time{}, nil
		}
		payload["pageToken"] = result.NextPageToken
	}
	return false, time.Time{}, nil
}
