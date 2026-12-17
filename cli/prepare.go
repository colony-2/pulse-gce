package cli

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"

	gce "github.com/colony-2/pulse-gce"
	"github.com/spf13/cobra"
)

func prepare(cmd *cobra.Command, action string, values settings) error {
	if runtime.GOOS != "linux" || runtime.GOARCH != "amd64" && runtime.GOARCH != "arm64" {
		return errors.New("preparation requires the Linux AMD64 or ARM64 package")
	}
	executable, err := os.Executable()
	if err != nil {
		return err
	}
	if executable, err = filepath.EvalSymlinks(executable); err != nil {
		return err
	}
	installed := filepath.Join(filepath.Dir(executable), "..", "libexec", "pulse-gce")
	tools, err := preparationTools(filepath.Join(installed, "tools"))
	if err != nil {
		return err
	}
	guests := map[string]string{}
	for _, arch := range []string{"arm64", "amd64"} {
		file := values["guest-"+arch]
		if file == "" {
			file = filepath.Join(installed, "pulse-gce-guest-"+arch)
		}
		guests[arch] = file
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), values.duration("timeout"))
	defer cancel()
	builder, err := gce.NewNativeBuilder(ctx, gce.NativeBuildConfig{
		Scope: scope(values), BuildAccount: values["build-account"], CanaryAccount: values["canary-account"], BuildBucket: values["build-bucket"],
		GitTool: tools["git"], GoTool: tools["go"],
		GuestBinaries: guests, PerGuestLimit: values.duration("bootstrap-timeout"), ImageProject: values["image-project"], Owner: values["owner"],
	}, nil)
	if err != nil {
		return err
	}
	defer builder.Close()
	published, err := builder.PublishCloud(ctx, gce.GitResolver{Tool: tools["git"], GoTool: tools["go"]}, values["c2j-version"], action == "upgrade")
	if err = errors.Join(printRows(cmd, "images", published), err); err != nil {
		return err
	}
	return savePreparationSettings(values)
}

func preparationTools(directory string) (map[string]string, error) {
	_, err := os.Lstat(directory)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	tools := map[string]string{}
	for _, tool := range []string{"git", "go"} {
		candidate := tool
		if err == nil {
			candidate = filepath.Join(directory, tool)
		}
		program, lookupErr := exec.LookPath(candidate)
		if lookupErr != nil {
			return nil, fmt.Errorf("preparation tool %s missing from the installation or manual PATH", tool)
		}
		tools[tool] = program
	}
	return tools, nil
}

func savePreparationSettings(values settings) error {
	target := values["preparation-settings-file"]
	directory := filepath.Dir(target)
	if err := os.MkdirAll(directory, 0700); err != nil {
		return err
	}
	output, err := os.CreateTemp(directory, ".preparation-")
	if err != nil {
		return err
	}
	defer os.Remove(output.Name())
	data := settings{}
	for _, spec := range append(append([]flagSpec{}, preparationScope...), maintenance...) {
		if value := values[spec.name]; value != "" && spec.name != "config" {
			data[spec.name] = value
		}
	}
	encodeErr := json.NewEncoder(output).Encode(data)
	if err := errors.Join(encodeErr, output.Sync(), output.Close()); err != nil {
		return err
	}
	return os.Rename(output.Name(), target)
}
