package pulsegce

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"

	api "github.com/colony-2/pulse-provider-api"
	"google.golang.org/api/idtoken"
)

type GuestIdentity struct {
	Project, ProjectNumber, Zone, InstanceID, Account string
}
type IdentityVerifier interface {
	Verify(context.Context, string, string) (GuestIdentity, error)
}
type GoogleIdentity struct{}

func (GoogleIdentity) Verify(ctx context.Context, token, audience string) (GuestIdentity, error) {
	claims, err := idtoken.Validate(ctx, token, audience)
	if err != nil || claims == nil || !oneOf(claims.Issuer, "https://accounts.google.com", "accounts.google.com") {
		return GuestIdentity{}, errors.New("invalid Google guest identity")
	}
	email, _ := claims.Claims["email"].(string)
	verified, _ := claims.Claims["email_verified"].(bool)
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return GuestIdentity{}, errors.New("invalid Google guest identity token")
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return GuestIdentity{}, errors.New("invalid Google guest identity token")
	}
	var signed struct {
		Google struct {
			Compute map[string]any `json:"compute_engine"`
		} `json:"google"`
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	decoder.UseNumber()
	if err := decoder.Decode(&signed); err != nil {
		return GuestIdentity{}, errors.New("invalid Google guest identity token")
	}
	read := func(name string) string {
		switch value := signed.Google.Compute[name].(type) {
		case string:
			return value
		case json.Number:
			return value.String()
		default:
			return ""
		}
	}
	identity := GuestIdentity{Project: read("project_id"), ProjectNumber: read("project_number"), Zone: read("zone"), InstanceID: read("instance_id"), Account: email}
	if !verified || !numericID.MatchString(identity.InstanceID) || !numericID.MatchString(identity.ProjectNumber) || email == "" {
		return GuestIdentity{}, errors.New("incomplete full-format Compute identity")
	}
	return identity, nil
}

func guestAudience(endpoint, id, challenge, purpose string) string {
	return endpoint + "/v1/" + purpose + "/" + id + "/" + challenge
}

func matchesIdentity(identity GuestIdentity, attempt Attempt, instanceID string) bool {
	return identity.Project == attempt.Scope.Project && identity.ProjectNumber == attempt.Scope.ProjectNumber && identity.Zone == attempt.Scope.Zone && identity.InstanceID == instanceID && identity.Account == attempt.Scope.GuestAccount && numericID.MatchString(instanceID)
}

type leaseEnvelope struct {
	Lease      api.Lease      `json:"lease"`
	Job        api.JobRef     `json:"job"`
	Allocation api.Allocation `json:"allocation"`
}

func (provider *Provider) GuestHandler(verifier IdentityVerifier) http.Handler {
	if verifier == nil {
		verifier = GoogleIdentity{}
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/lease/{id}/{challenge}", func(writer http.ResponseWriter, request *http.Request) {
		provider.serveGuest(writer, request, verifier, "lease")
	})
	mux.HandleFunc("POST /v1/ingest/{id}/{challenge}", func(writer http.ResponseWriter, request *http.Request) {
		provider.serveGuest(writer, request, verifier, "ingest")
	})
	if provider.cloud != nil {
		mux.HandleFunc("POST /v1/receipt/{id}/{challenge}", func(writer http.ResponseWriter, request *http.Request) {
			provider.serveCloudGuest(writer, request, verifier, "receipt")
		})
	}
	return mux
}

func (provider *Provider) serveGuest(writer http.ResponseWriter, request *http.Request, verifier IdentityVerifier, purpose string) {
	if provider.cloud != nil {
		provider.serveCloudGuest(writer, request, verifier, purpose)
		return
	}
	writer.Header().Set("Cache-Control", "no-store")
	ctx := request.Context()
	id := request.PathValue("id")
	if !launchIDPattern.MatchString(id) {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	attempt, err := provider.store.Attempt(ctx, id)
	if err != nil || attempt.Owner != provider.cfg.Owner || request.PathValue("challenge") != attempt.Challenge {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	bearer, found := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if !found || bearer == "" || len(bearer) > 16384 {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	identity, err := verifier.Verify(ctx, bearer, guestAudience(provider.cfg.GuestEndpoint, id, attempt.Challenge, purpose))
	if err != nil {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	if !matchesIdentity(identity, attempt, identity.InstanceID) {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	if purpose == "lease" {
		if !attempt.RedeemedAt.IsZero() || !attempt.CompletedAt.IsZero() || !provider.store.now().Before(attempt.ReadyBy) {
			writer.WriteHeader(http.StatusGone)
			return
		}
		if attempt.AdmittedAt.IsZero() {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		machine, err := provider.compute.Instance(ctx, attempt.Scope, attempt.VM)
		if err != nil || !ownsMachine(attempt, machine) || machine.BootDisk != attempt.VM || !matchesIdentity(identity, attempt, machine.ID) {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		disk, err := provider.compute.Disk(ctx, attempt.Scope, attempt.VM)
		if err != nil || !verifiedBoot(attempt, machine, disk) {
			writer.WriteHeader(http.StatusConflict)
			return
		}
		lease, err := provider.redeem(ctx, attempt, identity, machine, disk)
		if err != nil {
			writer.WriteHeader(http.StatusGone)
			return
		}
		writer.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(writer).Encode(lease)
		return
	}
	if !matchesIdentity(identity, attempt, attempt.InstanceID) || attempt.RedeemedAt.IsZero() {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	request.Body = http.MaxBytesReader(writer, request.Body, 8192)
	decoder := json.NewDecoder(request.Body)
	decoder.DisallowUnknownFields()
	var record GuestRecord
	if decoder.Decode(&record) != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) {
		writer.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := provider.store.appendGuest(ctx, id, record); err != nil {
		switch {
		case errors.Is(err, errSequence):
			writer.WriteHeader(http.StatusBadRequest)
		case errors.Is(err, errTerminal):
			writer.WriteHeader(http.StatusGone)
		default:
			writer.WriteHeader(http.StatusServiceUnavailable)
		}
		return
	}
	writer.WriteHeader(http.StatusNoContent)
}

func (provider *Provider) serveCloudGuest(writer http.ResponseWriter, request *http.Request, verifier IdentityVerifier, purpose string) {
	writer.Header().Set("Cache-Control", "no-store")
	id, challenge := request.PathValue("id"), request.PathValue("challenge")
	if !launchIDPattern.MatchString(id) || !noncePattern.MatchString(challenge) || !oneOf(purpose, "lease", "receipt") {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	value, ok := provider.cloud.mailboxes.Load(challenge)
	if !ok {
		writer.WriteHeader(http.StatusGone)
		return
	}
	box := value.(*mailbox)
	submission := box.submission
	deadline, _ := submission.ctx.Deadline()
	ctx, cancel := context.WithDeadline(request.Context(), deadline)
	defer cancel()
	defer context.AfterFunc(submission.ctx, cancel)()
	submission.mu.Lock()
	if !submission.active() || submission.box != box {
		submission.mu.Unlock()
		writer.WriteHeader(http.StatusGone)
		return
	}
	attempt, ready := box.attempt, box.ready
	submission.mu.Unlock()
	bearer, found := strings.CutPrefix(request.Header.Get("Authorization"), "Bearer ")
	if id != launchKey(attempt.Scope, attempt.Owner, attempt.LaunchID) || !found || bearer == "" || len(bearer) > 16384 {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	identity, err := verifier.Verify(ctx, bearer, guestAudience(provider.cfg.GuestEndpoint, id, challenge, purpose))
	if err != nil || !matchesIdentity(identity, attempt, identity.InstanceID) {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	if !ready {
		writer.WriteHeader(http.StatusConflict)
		return
	}
	if !matchesIdentity(identity, attempt, attempt.InstanceID) {
		writer.WriteHeader(http.StatusForbidden)
		return
	}
	if purpose == "receipt" {
		submission.mu.Lock()
		if !submission.active() || submission.box != box || !box.delivered || requestContextErr(ctx) != nil {
			submission.mu.Unlock()
			writer.WriteHeader(http.StatusGone)
			return
		}
		select {
		case <-box.receipt:
		default:
			submission.setResult(api.Accepted, "")
			close(box.receipt)
		}
		submission.mu.Unlock()
		writer.WriteHeader(http.StatusNoContent)
		return
	}
	if requestContextErr(ctx) != nil {
		writer.WriteHeader(http.StatusGone)
		return
	}
	machine, machineErr := provider.compute.Instance(ctx, attempt.Scope, attempt.VM)
	if machineErr != nil || !ownsMachine(attempt, machine) || requestContextErr(ctx) != nil {
		writer.WriteHeader(http.StatusConflict)
		return
	}
	disk, diskErr := provider.compute.Disk(ctx, attempt.Scope, attempt.VM)
	if requestContextErr(ctx) != nil {
		writer.WriteHeader(http.StatusGone)
		return
	}
	if diskErr != nil || !verifiedBoot(attempt, machine, disk) {
		writer.WriteHeader(http.StatusConflict)
		return
	}
	_ = http.NewResponseController(writer).SetWriteDeadline(attempt.ReadyBy)
	submission.mu.Lock()
	if !submission.active() || submission.box != box || submission.lease == "" || requestContextErr(ctx) != nil {
		submission.mu.Unlock()
		writer.WriteHeader(http.StatusGone)
		return
	}
	image := attempt.Image
	lease := leaseEnvelope{submission.lease, attempt.Job, api.Allocation{Base: image.Base, CPUMillis: image.CPUMillis, MemoryBytes: image.MemoryBytes, ScratchBytes: image.ScratchBytes, Capabilities: image.Capabilities}}
	submission.lease = ""
	box.delivered = true
	submission.mu.Unlock()
	writer.Header().Set("Content-Type", "application/json")
	writer.Header().Set("Pulse-Launch-Key", id)
	_ = json.NewEncoder(writer).Encode(lease)
}

func (provider *Provider) redeem(ctx context.Context, attempt Attempt, identity GuestIdentity, machine Machine, disk Disk) (leaseEnvelope, error) {
	provider.pendingMu.Lock()
	defer provider.pendingMu.Unlock()
	lease := provider.pending[attempt.LaunchID]
	if lease == "" {
		return leaseEnvelope{}, errTerminal
	}
	if err := provider.store.mutate(ctx, attempt.LaunchID, func(current *Attempt) error {
		now := provider.store.now().UTC()
		if current.AdmittedAt.IsZero() || !current.RedeemedAt.IsZero() || !current.CompletedAt.IsZero() || !now.Before(current.ReadyBy) || !verifiedBoot(*current, machine, disk) || !matchesIdentity(identity, *current, machine.ID) {
			return errTerminal
		}
		current.RedeemedAt = now
		current.InstanceID = machine.ID
		current.DiskID = disk.ID
		return nil
	}); err != nil {
		return leaseEnvelope{}, err
	}
	delete(provider.pending, attempt.LaunchID)
	image := attempt.Image
	return leaseEnvelope{lease, attempt.Job, api.Allocation{Base: image.Base, CPUMillis: image.CPUMillis, MemoryBytes: image.MemoryBytes, ScratchBytes: image.ScratchBytes, Capabilities: image.Capabilities}}, nil
}
