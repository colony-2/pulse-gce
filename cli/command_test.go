package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
)

func captureSettings(test *testing.T, home, working string, args ...string) (settings, error) {
	test.Helper()
	var captured settings
	root := command(home, working, func(_ *cobra.Command, _ string, _ []string, value settings) error { captured = value; return nil })
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return captured, err
}

const fixturePreparation = `{"owner":"prepare-owner","project":"worker-test","project-number":"1001","image-project":"image-test","image-project-number":"2002","zone":"us-central1-a","subnet":"projects/worker-test/regions/us-central1/subnetworks/private","guest-account":"pulse-guest@worker-test.iam.gserviceaccount.com","build-account":"pulse-bake@worker-test.iam.gserviceaccount.com","canary-account":"pulse-check@worker-test.iam.gserviceaccount.com","preparation-account":"pulse-prep@worker-test.iam.gserviceaccount.com","build-bucket":"pulse-inputs"}`

func TestPreparationUsesBootstrapConfigWithoutServing(test *testing.T) {
	home, working := test.TempDir(), test.TempDir()
	dir := filepath.Join(home, ".pulse", "gce")
	if err := os.MkdirAll(dir, 0700); err != nil {
		test.Fatal(err)
	}
	path := filepath.Join(dir, "preparation.json")
	if err := os.WriteFile(path, []byte(fixturePreparation), 0600); err != nil {
		test.Fatal(err)
	}
	serving := filepath.Join(dir, "provider.json")
	if err := os.WriteFile(serving, []byte(`{"image-project":"serving-images","owner":"server","guest-cert":"not-readable.pem","shared-key-file":"not-readable.secret"}`), 0600); err != nil {
		test.Fatal(err)
	}
	for _, action := range []string{"setup", "upgrade"} {
		values, err := captureSettings(test, home, working, action, "--c2j-version", "main")
		if err != nil || values["image-project"] != "image-test" || values["c2j-version"] != "main" || values["guest-cert"] != "" || values.duration("timeout") != 2*time.Hour {
			test.Fatalf("%s: unexpected configuration %v, %v", action, values, err)
		}
		for _, unsupported := range []string{"--authorize-image-preparation", "--prepare-endpoint=https://guest.invalid", "--prepare-bind=localhost:443", "--guest-bind=localhost:443", "--guest-cert=tls.pem", "--collector=collector.invalid:443"} {
			if values, err := captureSettings(test, home, working, action, unsupported); err == nil || values != nil {
				test.Fatalf("%s accepted %s: %v, %v", action, unsupported, values, err)
			}
		}
		if err := savePreparationSettings(values); err != nil {
			test.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), `"c2j-version":"main"`) || strings.Contains(string(data), "shared-key") {
		test.Fatalf("unexpected persisted preparation configuration: %q, %v", data, err)
	}
	data, err = os.ReadFile(serving)
	if err != nil || !strings.Contains(string(data), `"image-project":"serving-images"`) {
		test.Fatalf("serving config changed: %q, %v", data, err)
	}
}

func TestServingAliasesAndCloudRequired(test *testing.T) {
	home, working := test.TempDir(), test.TempDir()
	for _, action := range []string{"setup", "upgrade", "server", "images", "status", "launches", "logs", "clean"} {
		if values, err := captureSettings(test, home, working, action); err == nil || values != nil || !strings.Contains(err.Error(), "image-project") {
			test.Fatalf("%s did not require cloud configuration: %v, %v", action, values, err)
		}
	}
	canonical, err := captureSettings(test, home, working, "--owner=owner", "server", "--image-project=image-test", "-a", "EXAMPLE.test.:0443", "--tls-ca=./pki/ca", "--tls-cert=pki/cert", "--tls-key=./pki/key", "--tls-server-name=server.example.test")
	if err != nil {
		test.Fatal(err)
	}
	aliases, err := captureSettings(test, home, working, "server", "--image-project=image-test", "-o", "owner", "--outbound", "example.test:443", "--ca=pki/ca", "--cert=./pki/cert", "--key=pki/key", "--server-name=SERVER.example.test.", "--reconnect-attempts=1")
	if err != nil {
		test.Fatal(err)
	}
	for _, key := range []string{"mode", "collector", "tls-ca", "tls-cert", "tls-key", "tls-server-name", "reconnect-max-delay", "reconnect-reset-after"} {
		if canonical[key] != aliases[key] {
			test.Fatalf("alias mismatch for %s: %q vs %q", key, canonical[key], aliases[key])
		}
	}
}
