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

func TestCLICompatibility(test *testing.T) {
	home, working := test.TempDir(), test.TempDir()
	for _, action := range []string{"setup", "upgrade", "server"} {
		test.Run(action, func(test *testing.T) {
			canonical, err := captureSettings(test, home, working, "--owner=owner", action, "-a", "EXAMPLE.test.:0443", "--tls-ca=./pki/ca", "--tls-cert=pki/cert", "--tls-key=./pki/key", "--tls-server-name=server.example.test")
			if err != nil {
				test.Fatal(err)
			}
			legacy, err := captureSettings(test, home, working, action, "-o", "owner", "--outbound", "example.test:443", "--ca=pki/ca", "--cert=./pki/cert", "--key=pki/key", "--server-name=SERVER.example.test.", "--reconnect-attempts=1")
			if err != nil {
				test.Fatal(err)
			}
			for _, key := range []string{"mode", "collector", "tls-ca", "tls-cert", "tls-key", "tls-server-name", "reconnect-max-delay", "reconnect-reset-after"} {
				if canonical[key] != legacy[key] {
					test.Fatalf("alias mismatch for %s: %q vs %q", key, canonical[key], legacy[key])
				}
			}
			if _, ok := legacy.saved()["reconnect-attempts"]; ok {
				test.Fatal("deprecated attempts was persisted")
			}
		})
	}
	expected, err := captureSettings(test, home, working, "setup")
	if err != nil || expected["c2j-version"] != "bundled" || expected.duration("timeout") != 2*time.Hour || expected.duration("bootstrap-timeout") != 45*time.Minute || expected.duration("startup-timeout") != 30*time.Second || expected.duration("log-max-age") != 72*time.Hour || expected.integer("linux-capacity") != 1 || !expected.boolean("log-compress") {
		test.Fatalf("unexpected defaults %v, %v", expected, err)
	}
	for _, selector := range []string{"main", "latest", "v0.0.99", "16a70afc05294f99fb8badbd605d6bb3f6dacda4", "bundled"} {
		for _, action := range []string{"setup", "upgrade"} {
			values, err := captureSettings(test, home, working, action, "--c2j-version="+selector)
			if err != nil || values["c2j-version"] != selector {
				test.Fatalf("selector %q: %v %v", selector, values, err)
			}
		}
	}
}

func TestAliasesTiersRejectBeforeDispatch(test *testing.T) {
	home, working, configDir := test.TempDir(), test.TempDir(), test.TempDir()
	path := filepath.Join(configDir, "settings.json")
	write := func(data string) {
		if err := os.WriteFile(path, []byte(data), 0600); err != nil {
			test.Fatal(err)
		}
	}
	write(`{"outbound":"legacy.example:443","ca":"./ca.pem","tls-cert":"client.pem","tls-key":"key.pem","linux-capacity":7,"total-capacity":3,"log-compress":true,"owner":"saved","c2j-version":"main","reconnect-reset-after":"1m","reconnect-attempts":1}`)
	values, err := captureSettings(test, home, working, "-f", path, "setup", "-a", "new.example:443", "--ca", "./new-ca.pem", "-c", "0", "-l0", "--log-compress=false", "--reconnect-reset-after=0", "--c2j-version=bundled")
	if err != nil {
		test.Fatal(err)
	}
	if values["collector"] != "new.example:443" || values["tls-ca"] != filepath.Join(working, "new-ca.pem") || values["tls-cert"] != filepath.Join(configDir, "client.pem") || values["c2j-version"] != "bundled" || values.integer("total-capacity") != 0 || values.integer("linux-capacity") != 0 || values.boolean("log-compress") || values.duration("reconnect-reset-after") != 0 {
		test.Fatalf("precedence %+v", values)
	}
	write(`{"collector":"saved.example:443","tls-ca":"./ca.pem","ca":"ca.pem","owner":"saved","tls-cert":"cert","tls-key":"key"}`)
	values, err = captureSettings(test, home, working, "setup", "-f", path, "--outbound", "cli.example:443", "--collector", "CLI.example.:00443")
	if err != nil || values["collector"] != "cli.example:443" {
		test.Fatalf("same-tier normalized alias %+v %v", values, err)
	}
	for _, args := range [][]string{
		{"setup", "--outbound", "legacy.example:443", "-a", "canonical.example:443"},
		{"upgrade", "-a", "canonical.example:443", "--outbound", "legacy.example:443"},
		{"server", "--c2j-version=main"},
		{"setup", "--backend=docker"},
		{"setup", "--docker-socket=/tmp/docker.sock"},
		{"setup", "--shared-key-env=KEY", "--reverse-auth=mutual-key", "--reverse-transport=http"},
		{"setup", "--mode=INBOUND", "--outbound", "example.test:443"},
		{"logs", "id", "--stream=stdout", "--json"},
	} {
		if values, err := captureSettings(test, home, working, args...); err == nil || values != nil {
			test.Fatalf("unexpected dispatch for %v: %v %v", args, values, err)
		}
	}
	write(`{"collector":"saved.example:443","outbound":"other.example:443"}`)
	if values, err := captureSettings(test, home, working, "-f", path, "upgrade", "-a", "changed.example:443"); err == nil || !strings.Contains(err.Error(), "collector") || values != nil {
		test.Fatalf("saved alias conflict %v %v", values, err)
	}
}
