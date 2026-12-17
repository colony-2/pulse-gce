package cli

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"math/big"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	api "github.com/colony-2/pulse-provider-api"
	plugin "github.com/colony-2/pulse-provider-api/plugin"
)

type reverseFixture struct{}

func (reverseFixture) GetCapabilities(context.Context) (api.Capabilities, error) {
	return api.Capabilities{BasesComplete: true, Bases: []api.BaseCapabilities{{Name: "ubuntu-26.04-arm64", Capabilities: []string{}}, {Name: "ubuntu-26.04-amd64", Capabilities: []string{"nix"}}}}, nil
}
func (reverseFixture) Submit(context.Context, []api.Launch, api.SubmitOptions) ([]api.Submission, api.LogSubscription, error) {
	return nil, nil, errors.New("test fixture does not execute")
}
func (reverseFixture) List(context.Context, api.ListRequest) (api.ListResponse, error) {
	return api.ListResponse{Items: []api.Instance{}}, nil
}
func (reverseFixture) GetLaunchLog(context.Context, api.LaunchLogRequest) (api.LaunchLogResponse, error) {
	return api.LaunchLogResponse{Records: []api.LaunchLogRecord{{Sequence: 1, Timestamp: time.Now(), Source: api.LogSourceStdout, Data: []byte{0, 255, 0}}}, Finalized: true, NextPageToken: "checkpoint"}, nil
}

func issueCollectorCertificates(test *testing.T, dir string) (*tls.Config, map[string]string) {
	test.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		test.Fatal(err)
	}
	ca := x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "local tests"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), BasicConstraintsValid: true, IsCA: true, KeyUsage: x509.KeyUsageCertSign}
	root, err := x509.CreateCertificate(rand.Reader, &ca, &ca, pub, key)
	if err != nil {
		test.Fatal(err)
	}
	pemRoot := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: root})
	pool := x509.NewCertPool()
	pool.AppendCertsFromPEM(pemRoot)
	caPath := filepath.Join(dir, "ca.pem")
	if err := os.WriteFile(caPath, pemRoot, 0600); err != nil {
		test.Fatal(err)
	}
	issue := func(serial int64, name string, usage x509.ExtKeyUsage) (string, string) {
		public, private, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			test.Fatal(err)
		}
		leaf := x509.Certificate{SerialNumber: big.NewInt(serial), Subject: pkix.Name{CommonName: name}, NotBefore: ca.NotBefore, NotAfter: ca.NotAfter, DNSNames: []string{name}, KeyUsage: x509.KeyUsageDigitalSignature, ExtKeyUsage: []x509.ExtKeyUsage{usage}}
		cert, err := x509.CreateCertificate(rand.Reader, &leaf, &ca, public, key)
		if err != nil {
			test.Fatal(err)
		}
		rawKey, err := x509.MarshalPKCS8PrivateKey(private)
		if err != nil {
			test.Fatal(err)
		}
		certPath, keyPath := filepath.Join(dir, name+".crt"), filepath.Join(dir, name+".key")
		if err := os.WriteFile(certPath, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: cert}), 0600); err != nil {
			test.Fatal(err)
		}
		if err := os.WriteFile(keyPath, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: rawKey}), 0600); err != nil {
			test.Fatal(err)
		}
		return certPath, keyPath
	}
	serverCert, serverKey := issue(2, "collector.example.test", x509.ExtKeyUsageServerAuth)
	clientCert, clientKey := issue(3, "test-owner", x509.ExtKeyUsageClientAuth)
	keys, err := tls.LoadX509KeyPair(serverCert, serverKey)
	if err != nil {
		test.Fatal(err)
	}
	return &tls.Config{Certificates: []tls.Certificate{keys}, ClientCAs: pool, MinVersion: tls.VersionTLS13, NextProtos: []string{plugin.ReverseALPN}}, map[string]string{"ca": caPath, "cert": clientCert, "key": clientKey}
}

func TestLoopbackBaseline3TLSAndLegacyReconnect(test *testing.T) {
	for _, auth := range []string{"mtls", "mutual-key"} {
		test.Run(auth, func(test *testing.T) {
			dir := test.TempDir()
			tlsServer, paths := issueCollectorCertificates(test, dir)
			initial, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				test.Fatal(err)
			}
			address := initial.Addr().String()
			_ = initial.Close()
			args := []string{"server", "--image-project=image-test", "-o", "test-owner", "--outbound", address, "--ca", paths["ca"], "--server-name", "collector.example.test", "--reconnect-attempts=1", "--reconnect-reset-after=0", "--startup-timeout=250ms", "--reconnect-initial-delay=5ms", "--reconnect-max-delay=10ms", "--reverse-auth=" + auth}
			server := plugin.CollectorOptions{TLSConfig: tlsServer}
			if auth == "mtls" {
				args = append(args, "--cert", paths["cert"], "--key", paths["key"])
				server.Authorize = func(_ context.Context, state tls.ConnectionState) (string, error) {
					return state.PeerCertificates[0].Subject.CommonName, nil
				}
				tlsServer.ClientAuth = tls.RequireAndVerifyClientCert
			} else {
				key := strings.Repeat("k", 40)
				test.Setenv("PULSE_GCE_TEST_SECRET", key)
				args = append(args, "--shared-key-env=PULSE_GCE_TEST_SECRET")
				server.AuthMode = plugin.ReverseAuthMutualKey
				tlsServer.NextProtos = []string{plugin.ReverseKeyALPN}
				server.MutualKeys = map[string][]byte{"test-owner": []byte(key)}
			}
			values, err := captureSettings(test, dir, dir, args...)
			if err != nil {
				test.Fatal(err)
			}
			options, err := reverseOptions(values)
			if err != nil {
				test.Fatal(err)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()
			result := make(chan error, 1)
			go func() { result <- runReverse(ctx, reverseFixture{}, options) }()
			// Leave the port closed for substantially longer than one permitted retry.
			select {
			case err := <-result:
				test.Fatalf("reconnect stopped before collector arrived: %v", err)
			case <-time.After(80 * time.Millisecond):
			}
			listener, err := net.Listen("tcp", address)
			if err != nil {
				test.Fatal(err)
			}
			collector, err := plugin.StartCollector(ctx, listener, server)
			if err != nil {
				_ = listener.Close()
				test.Fatal(err)
			}
			defer collector.Close()
			var provider api.Provider
			for provider == nil {
				snapshot, err := collector.Snapshot()
				if err != nil {
					test.Fatal(err)
				}
				for _, entry := range snapshot.Providers {
					if entry.ID == "test-owner" {
						provider = entry.Provider
					}
				}
				if provider == nil {
					select {
					case err := <-result:
						test.Fatalf("reverse provider stopped: %v", err)
					case <-ctx.Done():
						test.Fatal("reverse provider never registered")
					case <-time.After(time.Millisecond):
					}
				}
			}
			capability, err := provider.GetCapabilities(ctx)
			if err != nil || !capability.BasesComplete || len(capability.Bases) != 2 || capability.Bases[1].Name != "ubuntu-26.04-amd64" {
				test.Fatalf("baseline-3 capabilities %+v %v", capability, err)
			}
			archive, ok := provider.(api.ProviderWithLaunchLogs)
			if !ok {
				test.Fatal("collector did not expose launch log history")
			}
			page, err := archive.GetLaunchLog(ctx, api.LaunchLogRequest{LaunchID: "launch"})
			if err != nil || page.NextPageToken != "checkpoint" || len(page.Records) != 1 || string(page.Records[0].Data) != "\x00\xff\x00" {
				test.Fatalf("baseline-3 binary history %+v %v", page, err)
			}
			cancel()
			select {
			case <-result:
			case <-time.After(time.Second):
				test.Fatal("reverse run did not stop")
			}
		})
	}
}
