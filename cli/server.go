package cli

import (
	"bufio"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"math"
	"net"
	"net/http"
	"os"
	"time"

	gce "github.com/colony-2/pulse-gce"
	api "github.com/colony-2/pulse-provider-api"
	plugin "github.com/colony-2/pulse-provider-api/plugin"
	"github.com/spf13/cobra"
)

func reverseOptions(values settings) (plugin.RunOptions, error) {
	host, _, err := net.SplitHostPort(values["collector"])
	if err != nil || host == "" {
		return plugin.RunOptions{}, errors.New("invalid reverse collector address")
	}
	name := values["name"]
	if name == "" {
		name = values["owner"]
	}
	serverName := values["tls-server-name"]
	if serverName == "" {
		serverName = host
	}
	tlsConfig := &tls.Config{MinVersion: tls.VersionTLS13, ServerName: serverName, NextProtos: []string{plugin.ReverseALPN}}
	if path := values["tls-ca"]; path != "" {
		data, err := os.ReadFile(path)
		if err != nil {
			return plugin.RunOptions{}, errors.New("cannot read collector CA file")
		}
		tlsConfig.RootCAs = x509.NewCertPool()
		if !tlsConfig.RootCAs.AppendCertsFromPEM(data) {
			return plugin.RunOptions{}, errors.New("invalid collector CA file")
		}
	}
	if tlsConfig.RootCAs == nil {
		tlsConfig.RootCAs, err = x509.SystemCertPool()
		if err != nil || tlsConfig.RootCAs == nil {
			return plugin.RunOptions{}, errors.New("cannot load system TLS roots")
		}
	}
	options := plugin.RunOptions{Address: values["collector"], TLSConfig: tlsConfig, Init: plugin.Initialization{Name: name, BaseDir: values["state-dir"]}, StartupTimeout: values.duration("startup-timeout"), Serve: plugin.ServeOptions{ShutdownTimeout: values.duration("shutdown-timeout"), Concurrency: values.integer("rpc-concurrency"), MaxMessageBytes: values.integer("max-message-bytes")}, Reconnect: plugin.RestartPolicy{MaxAttempts: math.MaxInt, InitialDelay: values.duration("reconnect-initial-delay"), MaxDelay: values.duration("reconnect-max-delay"), HealthyResetInterval: values.duration("reconnect-reset-after"), Multiplier: 2}}
	if values["reverse-auth"] == "mtls" {
		key, err := tls.LoadX509KeyPair(values["tls-cert"], values["tls-key"])
		if err != nil {
			return plugin.RunOptions{}, errors.New("cannot load collector client certificate and key")
		}
		tlsConfig.Certificates = []tls.Certificate{key}
	} else {
		options.AuthMode = plugin.ReverseAuthMutualKey
		tlsConfig.NextProtos = []string{plugin.ReverseKeyALPN}
		var source plugin.MutualKeySource
		if path := values["shared-key-file"]; path != "" {
			file, err := os.Open(path)
			if err != nil {
				return plugin.RunOptions{}, errors.New("cannot read shared key file")
			}
			defer file.Close()
			info, err := file.Stat()
			if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > plugin.MaxMutualKeyBytes+2 {
				return plugin.RunOptions{}, errors.New("shared key file must be private and bounded")
			}
			source.Stdin = bufio.NewReader(file)
		} else {
			source.EnvName = values["shared-key-env"]
			source.LookupEnv = os.LookupEnv
		}
		key, err := plugin.LoadMutualKey(source)
		if err != nil {
			return plugin.RunOptions{}, errors.New("invalid mutual-key secret")
		}
		options.MutualKey = key
		options.MutualKey = key
	}
	return options, nil
}

func serve(cmd *cobra.Command, values settings) error {
	options, err := reverseOptions(values)
	if err != nil {
		return err
	}
	if values["guest-bind"] == "" || values["guest-cert"] == "" || values["guest-key"] == "" {
		return errors.New("guest-bind, guest-cert and guest-key are required")
	}
	pair, err := tls.LoadX509KeyPair(values["guest-cert"], values["guest-key"])
	if err != nil {
		return errors.New("cannot load private guest TLS certificate and key")
	}
	capacity := values.integer("linux-capacity")
	if values["total-capacity"] != "" {
		capacity = min(capacity, values.integer("total-capacity"))
	}
	ctx, cancel := context.WithCancel(cmd.Context())
	defer cancel()
	compute, err := gce.NewADCCompute(ctx)
	if err != nil {
		return err
	}
	config := gce.Config{Owner: values["owner"], Scope: scope(values), Capacity: capacity, GuestEndpoint: values["guest-endpoint"], Poll: values.duration("poll-interval")}
	var store *gce.Store
	if values["image-project"] != "" {
		config.Cloud = &gce.CloudConfig{ImageProject: values["image-project"], SerialView: values["serial-view"], PreemptionView: values["preemption-view"]}
	} else {
		store, err = gce.OpenStore(values["state-dir"], storeOptions(values, false))
		if err != nil {
			return err
		}
		defer store.Close()
	}
	provider, err := gce.New(config, store, compute)
	if err != nil {
		return err
	}
	defer provider.Close()
	listener, err := net.Listen("tcp", values["guest-bind"])
	if err != nil {
		return err
	}
	defer listener.Close()
	endpoint := &http.Server{Handler: provider.GuestHandler(nil), TLSConfig: &tls.Config{MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{pair}}, ReadHeaderTimeout: 5 * time.Second, ReadTimeout: 8 * time.Second, WriteTimeout: 30 * time.Second, MaxHeaderBytes: 32 << 10}
	serving := make(chan error, 1)
	go func() { serving <- endpoint.ServeTLS(listener, "", "") }()
	reconciled := make(chan struct{})
	go func() {
		defer close(reconciled)
		if config.Cloud != nil {
			return
		}
		ticker := time.NewTicker(values.duration("poll-interval"))
		defer ticker.Stop()
		for {
			window, done := context.WithTimeout(ctx, 30*time.Second)
			if err := provider.Reconcile(window); err != nil && ctx.Err() == nil {
				fmt.Fprintf(cmd.ErrOrStderr(), "reconciliation: %v\n", err)
			}
			done()
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	reverse := make(chan error, 1)
	go func() { reverse <- runReverse(ctx, provider, options) }()
	select {
	case err = <-serving:
		cancel()
		<-reverse
	case err = <-reverse:
		cancel()
	}
	shutdown, done := context.WithTimeout(context.Background(), values.duration("shutdown-timeout"))
	defer done()
	if stopErr := endpoint.Shutdown(shutdown); stopErr != nil {
		_ = endpoint.Close()
	}
	<-reconciled
	if errors.Is(err, context.Canceled) && cmd.Context().Err() != nil {
		return nil
	}
	return err
}

func runReverse(ctx context.Context, provider api.Provider, options plugin.RunOptions) error {
	return plugin.Run(ctx, func(_ context.Context, _ plugin.Init) (api.Provider, plugin.Cleanup, error) {
		return provider, nil, nil
	}, options)
}
