package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	gce "github.com/colony-2/pulse-gce"
	"github.com/spf13/cobra"
)

var Version = "0.1.0"

type dispatch func(*cobra.Command, string, []string, settings) error

func NewCommand() *cobra.Command {
	home, _ := os.UserHomeDir()
	working, _ := os.Getwd()
	return command(home, working, run)
}

func command(home, working string, execute dispatch) *cobra.Command {
	root := &cobra.Command{Use: "pulse-gce", Short: "Pulse reverse provider for fixed GCE Spot workers", Version: Version, SilenceUsage: true, SilenceErrors: true}
	root.CompletionOptions.DisableDefaultCmd = true
	global := map[string][]*input{}
	addFlags(root, true, shared, working, global)
	defaults := settings{}
	for _, spec := range append(append([]flagSpec{}, shared...), maintenance...) {
		defaults[spec.name] = spec.initial
	}
	defaults["config"] = filepath.Join(home, ".pulse", "gce", "provider.json")
	defaults["runtime-dir"] = filepath.Join(home, ".pulse", "gce", "runtime")
	defaults["preparation-settings-file"] = filepath.Join(home, ".pulse", "gce", "preparation.json")
	makeCommand := func(use, action string, args cobra.PositionalArgs, specs []flagSpec) *cobra.Command {
		sub := &cobra.Command{Use: use, Args: args}
		local := map[string][]*input{}
		addFlags(sub, false, specs, working, local)
		sub.RunE = func(active *cobra.Command, args []string) error {
			explicitGlobal, err := explicit(global)
			if err != nil {
				return err
			}
			explicitLocal, err := explicit(local)
			if err != nil {
				return err
			}
			baseline := merge(defaults)
			for _, spec := range specs {
				baseline[spec.name] = spec.initial
			}
			chosen := merge(explicitGlobal, explicitLocal)
			return resolve(active, action, args, baseline, chosen, execute)
		}
		return sub
	}
	root.AddCommand(makeCommand("setup", "setup", cobra.NoArgs, maintenance), makeCommand("upgrade", "upgrade", cobra.NoArgs, maintenance), makeCommand("server", "server", cobra.NoArgs, nil), makeCommand("status", "status", cobra.NoArgs, []flagSpec{jsonFlag}), makeCommand("images", "images", cobra.NoArgs, []flagSpec{jsonFlag}))
	root.AddCommand(makeCommand("clean", "clean", cobra.NoArgs, []flagSpec{option("apply", "", "bool", "false", "delete older eligible images"), option("deletion-approval", "", "path", "", "reviewed target and rehearsal sign-off JSON")}))
	launches := makeCommand("launches", "launches", cobra.NoArgs, append([]flagSpec{jsonFlag}, listFlags...))
	launches.AddCommand(makeCommand("show LAUNCH_ID", "show", cobra.ExactArgs(1), []flagSpec{jsonFlag}))
	root.AddCommand(launches, makeCommand("logs [LAUNCH_ID]", "logs", cobra.MaximumNArgs(1), logFlags))
	return root
}

func resolve(cmd *cobra.Command, action string, args []string, defaults, chosen settings, execute dispatch) error {
	preparation := action == "setup" || action == "upgrade"
	path, custom := chosen["config"]
	if !custom {
		path = defaults["config"]
		if preparation {
			path = defaults["preparation-settings-file"]
		}
	}
	if path == "" {
		return errors.New("empty config path")
	}
	file, err := readSettings(path, custom)
	if err != nil {
		return err
	}
	if preparation {
		allowed := map[string]bool{}
		for _, spec := range append(append([]flagSpec{}, preparationScope...), maintenance...) {
			allowed[spec.name] = true
		}
		for name := range merge(file, chosen) {
			if !allowed[name] {
				return fmt.Errorf("%s is not a preparation setting; use separate bootstrap and serving configuration", name)
			}
		}
	}
	values := merge(defaults, file, chosen)
	values["config"] = path
	if _, ok := chosen["offset"]; ok {
		values["offset-explicit"] = "true"
	}
	if err := values.validate(action); err != nil {
		return err
	}
	return execute(cmd, action, args, values)
}

func run(cmd *cobra.Command, action string, args []string, values settings) error {
	switch action {
	case "server":
		return serve(cmd, values)
	case "setup", "upgrade":
		return prepare(cmd, action, values)
	default:
		return inspectCloud(cmd, action, args, values)
	}
}

func scope(values settings) gce.Scope {
	return gce.Scope{Project: values["project"], ProjectNumber: values["project-number"], Zone: values["zone"], Subnet: values["subnet"], GuestAccount: values["guest-account"]}
}

func printJSON(writer io.Writer, value any) error { return json.NewEncoder(writer).Encode(value) }

func printRows(cmd *cobra.Command, action string, value any) error {
	switch rows := value.(type) {
	case []gce.VerifiedImage:
		for _, image := range rows {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\n", image.Base, image.Machine, image.Image.ID, image.Commit); err != nil {
				return err
			}
		}
		return nil
	}
	return printJSON(cmd.OutOrStdout(), value)
}
