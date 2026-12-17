package pulsegce

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	api "github.com/colony-2/pulse-provider-api"
)

type Scope struct {
	Project       string `json:"project"`
	ProjectNumber string `json:"project_number"`
	Zone          string `json:"zone"`
	Subnet        string `json:"subnet"`
	GuestAccount  string `json:"guest_account"`
}

type InstanceSpec struct {
	Attempt     Attempt
	Endpoint    string
	MaxRun      time.Duration
	Correlation string
}

type Attempt struct {
	LaunchID, Owner, VM, RequestID, Challenge, InstanceID, DiskID string
	Job                                                           api.JobRef
	Scope                                                         Scope
	Image                                                         VerifiedImage
	CreatedAt, ReadyBy                                            time.Time
}

type Operation struct {
	Name, TargetID                                     string
	TargetLink, Zone, ClientOperationID, SourceMissing string
	Done, Failed, Exhausted                            bool
}

type Machine struct {
	ID, BootDisk, Challenge, Status string
	ObservedAt                      time.Time
	OtherAutoDelete                 bool
}

type Disk struct{ ID, Challenge, SourceImageID string }

var ErrResourceNotFound = errors.New("compute resource not found")
var launchIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]{1,128}$`)

type Compute interface {
	Insert(context.Context, InstanceSpec) (Operation, error)
	Operation(context.Context, Scope, string) (Operation, error)
	Instance(context.Context, Scope, string) (Machine, error)
	Disk(context.Context, Scope, string) (Disk, error)
	DeleteInstance(context.Context, Scope, string) error
	DeleteDisk(context.Context, Scope, string) error
}

type Config struct {
	Owner                        string
	Scope                        Scope
	Capacity                     int
	GuestEndpoint                string
	ProvisionLimit, MaxRun, Poll time.Duration
	Cloud                        *CloudConfig
}

type Provider struct {
	cfg     Config
	compute Compute
	cloud   *cloudRuntime
}

var _ api.ProviderWithLaunchLogs = (*Provider)(nil)

func New(config Config, compute Compute) (*Provider, error) {
	endpoint, err := url.Parse(config.GuestEndpoint)
	if config.Owner == "" || !resourceName.MatchString(config.Scope.Project) || !resourceName.MatchString(config.Scope.Zone) || config.Scope.Subnet == "" || !numericID.MatchString(config.Scope.ProjectNumber) || !strings.Contains(config.Scope.GuestAccount, "@") || config.Capacity < 0 || err != nil || endpoint.Scheme != "https" || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" || (endpoint.Path != "" && endpoint.Path != "/") || compute == nil {
		return nil, errors.New("owner, project, project number, zone, subnet, guest account, private HTTPS endpoint and valid capacity are required")
	}
	config.GuestEndpoint = strings.TrimSuffix(config.GuestEndpoint, "/")
	for _, entry := range []struct {
		value    *time.Duration
		fallback time.Duration
	}{{&config.ProvisionLimit, 5 * time.Minute}, {&config.MaxRun, 10 * time.Minute}, {&config.Poll, 2 * time.Second}} {
		if *entry.value < 0 {
			return nil, errors.New("negative provider safety duration")
		}
		if *entry.value == 0 {
			*entry.value = entry.fallback
		}
	}
	if config.MaxRun < 30*time.Second || config.MaxRun > 24*time.Hour {
		return nil, errors.New("GCE safety timer must be between 30 seconds and 24 hours")
	}
	if config.Cloud == nil {
		return nil, errors.New("a dedicated image project and restricted serial log view are required")
	}
	return newCloudProvider(config, compute)
}

func (provider *Provider) GetCapabilities(ctx context.Context) (api.Capabilities, error) {
	return provider.cloudCapabilities(ctx)
}

func validLaunch(launch api.Launch) bool {
	if !launchIDPattern.MatchString(launch.LaunchID) || launch.Lease == "" || !utf8.ValidString(string(launch.Lease)) || len(launch.Lease) > 1<<20 || launch.Base == "" || launch.TimeoutSeconds < 0 || launch.TimeoutSeconds > 31536000 || launch.Job.InstanceID == "" || launch.Job.TenantID == "" || launch.Job.JobID == "" {
		return false
	}
	endpoint, err := url.Parse(launch.Job.JobDB)
	if err != nil || (endpoint.Scheme != "http" && endpoint.Scheme != "https") || endpoint.Host == "" || endpoint.User != nil || endpoint.RawQuery != "" || endpoint.Fragment != "" {
		return false
	}
	for _, quantity := range []int64{launch.CPUMillis, launch.MemoryBytes, launch.ScratchBytes} {
		if quantity < 0 || quantity > api.MaxQuantity {
			return false
		}
	}
	return true
}

func matches(pattern, value string) bool {
	parts := strings.Split(pattern, "*")
	if len(parts) == 1 {
		return pattern == value
	}
	if !strings.HasPrefix(value, parts[0]) {
		return false
	}
	value = strings.TrimPrefix(value, parts[0])
	last := parts[len(parts)-1]
	if !strings.HasSuffix(value, last) {
		return false
	}
	value = strings.TrimSuffix(value, last)
	for _, part := range parts[1 : len(parts)-1] {
		_, rest, found := strings.Cut(value, part)
		if !found {
			return false
		}
		value = rest
	}
	return true
}

func imageFits(image VerifiedImage, allocation api.Allocation) bool {
	if !matches(allocation.Base, image.Base) || allocation.CPUMillis > image.CPUMillis || allocation.MemoryBytes > image.MemoryBytes || allocation.ScratchBytes > image.ScratchBytes {
		return false
	}
	for _, need := range allocation.Capabilities {
		if !slices.Contains(image.Capabilities, need) {
			return false
		}
	}
	return true
}

func randomFence() (string, string, error) {
	var request, nonce [16]byte
	if _, err := rand.Read(request[:]); err != nil {
		return "", "", err
	}
	if _, err := rand.Read(nonce[:]); err != nil {
		return "", "", err
	}
	request[6] = (request[6] & 0x0f) | 0x40
	request[8] = (request[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", request[:4], request[4:6], request[6:8], request[8:10], request[10:]), hex.EncodeToString(nonce[:]), nil
}

func (provider *Provider) Submit(ctx context.Context, launches []api.Launch, options api.SubmitOptions) ([]api.Submission, api.LogSubscription, error) {
	if len(launches) == 0 || len(launches) > api.MaxBatch {
		return nil, nil, errors.New("invalid launch batch length")
	}
	seen := map[string]bool{}
	for _, launch := range launches {
		if seen[launch.LaunchID] {
			return nil, nil, errors.New("duplicate launch ID in batch")
		}
		seen[launch.LaunchID] = true
	}
	return provider.cloudBatch(ctx, launches, options)
}

func (provider *Provider) GetLaunchLog(ctx context.Context, request api.LaunchLogRequest) (api.LaunchLogResponse, error) {
	return provider.cloud.inspector.GetLaunchLog(ctx, request)
}

func (provider *Provider) List(ctx context.Context, request api.ListRequest) (api.ListResponse, error) {
	return provider.cloud.inspector.List(ctx, request)
}

func ownsMachine(attempt Attempt, machine Machine) bool {
	return numericID.MatchString(machine.ID) && machine.Challenge == attempt.Challenge && (attempt.InstanceID == "" || attempt.InstanceID == machine.ID)
}
func ownsDisk(attempt Attempt, disk Disk) bool {
	return numericID.MatchString(disk.ID) && disk.Challenge == attempt.Challenge && (attempt.DiskID == "" || disk.ID == attempt.DiskID)
}

func verifiedBoot(attempt Attempt, machine Machine, disk Disk) bool {
	return ownsMachine(attempt, machine) && machine.BootDisk == attempt.VM && ownsDisk(attempt, disk) && disk.SourceImageID == attempt.Image.Image.ID
}

func ignoreMissing(err error) error {
	if errors.Is(err, ErrResourceNotFound) {
		return nil
	}
	return err
}

func wait(ctx context.Context, delay time.Duration) bool {
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
