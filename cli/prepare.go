package cli

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"os"
	"os/exec"

	gce "github.com/colony-2/pulse-gce"
	"github.com/spf13/cobra"
)

func prepare(cmd *cobra.Command, values settings) error {
	if !values.boolean("authorize-image-preparation") {
		return errors.New("setup and upgrade require separate operator authorization; pass --authorize-image-preparation only for an approved build project and budget")
	}
	for _, tool := range []string{"git", "go"} {
		if _, err := exec.LookPath(tool); err != nil {
			return fmt.Errorf("preparation requires %s", tool)
		}
	}
	keypair, err := tls.LoadX509KeyPair(values["guest-cert"], values["guest-key"])
	if err != nil {
		return errors.New("preparation requires a valid private endpoint TLS cert and key")
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), values.duration("timeout"))
	defer cancel()
	compute, err := gce.NewADCCompute(ctx)
	if err != nil {
		return err
	}
	var store *gce.Store
	if values["image-project"] == "" {
		store, err = gce.OpenStore(values["state-dir"], storeOptions(values, false))
		if err != nil {
			return err
		}
		defer store.Close()
	}
	endpoint, bind := values["prepare-endpoint"], values["prepare-bind"]
	if endpoint == "" {
		endpoint = values["guest-endpoint"]
	}
	if bind == "" {
		bind = values["guest-bind"]
	}
	builder, err := gce.NewNativeBuilder(gce.NativeBuildConfig{Scope: scope(values), BuildAccount: values["build-account"], Endpoint: endpoint, Bind: bind, TLS: keypair, GuestBinaries: map[string]string{"arm64": values["guest-arm64"], "amd64": values["guest-amd64"]}, PerGuestLimit: values.duration("bootstrap-timeout"), ImageProject: values["image-project"], Owner: values["owner"]}, store, compute)
	if err != nil {
		return err
	}
	defer builder.Close()
	if values["image-project"] != "" {
		published, err := builder.PublishCloud(ctx, gce.GitResolver{}, values["c2j-version"])
		return errors.Join(printRows(cmd, "images", published), err)
	}
	return executePreparation(ctx, cmd, store, builder, values)
}

func executePreparation(ctx context.Context, cmd *cobra.Command, store *gce.Store, builder *gce.NativeBuilder, values settings) error {
	writer := cmd.ErrOrStderr()
	interactive := values["progress"] == "interactive"
	if values["progress"] == "auto" {
		if file, ok := writer.(*os.File); ok {
			if info, err := file.Stat(); err == nil {
				interactive = info.Mode()&os.ModeCharDevice != 0
			}
		}
	}
	if interactive {
		defer fmt.Fprintln(writer)
	}
	progress := func(text string) {
		if interactive {
			fmt.Fprintf(writer, "\r%-70s", text)
		} else {
			fmt.Fprintln(writer, text)
		}
	}
	generation, err := gce.Prepare(ctx, store, gce.GitResolver{}, builder, gce.Preparation{Project: values["project"], Zone: values["zone"], Subnet: values["subnet"], Selector: values["c2j-version"], LockDigest: builder.LockDigest(), PerGuestLimit: values.duration("bootstrap-timeout"), Settings: values.saved(), SettingsSource: values["settings-source"], Progress: progress})
	if err != nil {
		return err
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "prepared %s at %s\n", generation.Selector, generation.Commit); err != nil {
		return err
	}
	return printRows(cmd, "images", generation.Images)
}
