package pulsegce

import (
	"context"
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
	"testing"
	"time"
)

func gitTest(test *testing.T, repo string, args ...string) string {
	test.Helper()
	command := exec.Command("git", append([]string{"-C", repo, "-c", "user.name=Test", "-c", "user.email=test@example.com"}, args...)...)
	output, err := command.CombinedOutput()
	if err != nil {
		test.Fatalf("git %v: %s %v", args, output, err)
	}
	return strings.TrimSpace(string(output))
}

type countingResolver struct {
	resolver GitResolver
	calls    int
}

func (resolver *countingResolver) Resolve(ctx context.Context, selector string) (string, error) {
	resolver.calls++
	return resolver.resolver.Resolve(ctx, selector)
}

type fakeBuilder struct {
	test    *testing.T
	built   []BuildInput
	abandon []VerifiedImage
	fail    bool
	onBuild func()
}

func (builder *fakeBuilder) ResolveUbuntu(_ context.Context, profile Profile) (ImageRef, error) {
	return fakeImage(profile, BundledCommit).Ubuntu, nil
}
func (builder *fakeBuilder) Available(_ context.Context, _ VerifiedImage) (bool, error) {
	return true, nil
}
func (builder *fakeBuilder) PrepareAndVerify(_ context.Context, input BuildInput) (VerifiedImage, error) {
	builder.built = append(builder.built, input)
	if builder.onBuild != nil {
		builder.onBuild()
		builder.onBuild = nil
	}
	ready := fakeImage(input.Profile, input.Commit)
	ready.BuildKey = input.Key
	ready.Image.Name = "image-" + input.Profile.Arch + "-" + input.Commit[:10]
	if builder.fail && input.Profile.Arch == "amd64" {
		return ready, errors.New("canary did not verify; raw credential SENTINEL-DO-NOT-STORE")
	}
	return ready, nil
}
func (builder *fakeBuilder) Abandon(_ context.Context, image VerifiedImage) error {
	builder.abandon = append(builder.abandon, image)
	return nil
}

func TestMainPinsOnceReusesAndRollsBack(test *testing.T) {
	ctx := context.Background()
	repository := test.TempDir()
	gitTest(test, repository, "init", "-q", "-b", "main")
	gitTest(test, repository, "commit", "--allow-empty", "-qm", "release")
	gitTest(test, repository, "tag", "-a", "v2.0.0", "-m", "release")
	tagged := gitTest(test, repository, "rev-parse", "HEAD")
	gitTest(test, repository, "commit", "--allow-empty", "-qm", "main")
	main := gitTest(test, repository, "rev-parse", "HEAD")
	resolver := &countingResolver{resolver: GitResolver{Remote: repository}}
	if latest, err := resolver.resolver.Resolve(ctx, "latest"); err != nil || latest != tagged || latest == main {
		test.Fatalf("stable release resolution %s %v", latest, err)
	}
	store := openTestStore(test, StoreOptions{})
	settings := map[string]json.RawMessage{"c2j-version": json.RawMessage(`"main"`)}
	preparation := Preparation{Project: testScope.Project, Zone: testScope.Zone, Subnet: testScope.Subnet, Selector: "main", LockDigest: strings.Repeat("3", 64), PerGuestLimit: time.Second, Settings: settings}
	builder := &fakeBuilder{test: test}
	var advanced string
	builder.onBuild = func() {
		gitTest(test, repository, "commit", "--allow-empty", "-qm", "advanced")
		advanced = gitTest(test, repository, "rev-parse", "HEAD")
	}
	result, err := Prepare(ctx, store, resolver, builder, preparation)
	if err != nil || resolver.calls != 1 || len(builder.built) != 2 || result.Commit != main || builder.built[0].Commit != main || builder.built[1].Commit != main {
		test.Fatalf("branch not pinned: builds=%+v resolves=%d error=%v", builder.built, resolver.calls, err)
	}
	builder.fail = true
	preparation.Selector = advanced
	preparation.Settings = map[string]json.RawMessage{"c2j-version": json.RawMessage(`"failed-choice"`)}
	if _, err := Prepare(ctx, store, resolver, builder, preparation); err == nil {
		test.Fatal("activated a failed architecture")
	}
	prior, err := store.Catalog(ctx)
	if err != nil || prior.Commit != main || len(prior.Images) != 2 || len(builder.abandon) != 2 || builder.built[2].Commit != advanced || builder.built[3].Commit != advanced {
		test.Fatalf("rollback failed: catalog=%+v abandoned=%+v error=%v", prior, builder.abandon, err)
	}
	reopened, err := OpenStore(store.directory, StoreOptions{ReadOnly: true})
	if err != nil {
		test.Fatal(err)
	}
	defer reopened.Close()
	prior, err = reopened.Catalog(ctx)
	beforeJSON, _ := json.Marshal(result)
	afterJSON, _ := json.Marshal(prior)
	if err != nil || string(beforeJSON) != string(afterJSON) || prior.Selector != "main" || string(prior.Settings["c2j-version"]) != `"main"` {
		test.Fatalf("existing pair or saved selector changed: %+v %v", prior, err)
	}
	failure, err := reopened.LastPreparationFailure(ctx, preparation.Project, preparation.Zone, preparation.Subnet)
	if err != nil || failure == nil || failure.At.IsZero() || failure.Stage != "prepare_and_verify" || failure.Base != "ubuntu-26.04-amd64" || failure.Commit != advanced || failure.Reason != "image build or canary verification failed" {
		test.Fatalf("invalid sanitized preparation failure: %+v %v", failure, err)
	}
	var raw string
	if err := reopened.db.QueryRow(`SELECT body FROM preparation_failures`).Scan(&raw); err != nil || strings.Contains(raw, "SENTINEL") || strings.Contains(raw, "failed-choice") {
		test.Fatalf("raw candidate details persisted: %v", err)
	}
	preparation.Selector, preparation.Settings = "main", settings
	builder.fail = false
	if result, err := Prepare(ctx, store, resolver, builder, preparation); err != nil || result.Commit != advanced {
		test.Fatalf("advance failed %+v %v", result, err)
	}
	if failure, err := reopened.LastPreparationFailure(ctx, preparation.Project, preparation.Zone, preparation.Subnet); err != nil || failure != nil {
		test.Fatalf("successful activation did not clear candidate failure: %+v %v", failure, err)
	}
	before := len(builder.built)
	if result, err := Prepare(ctx, store, resolver, builder, preparation); err != nil || result.Commit != advanced || len(builder.built) != before || resolver.calls != 4 {
		test.Fatalf("reuse failed builds=%d resolves=%d catalog=%+v error=%v", len(builder.built), resolver.calls, result, err)
	}
}
