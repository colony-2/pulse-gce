package cli

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	gce "github.com/colony-2/pulse-gce"
	"github.com/spf13/cobra"
)

const Version = "0.1.0"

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
	defaults["state-dir"] = filepath.Join(home, ".pulse", "gce", "state")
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
	path, custom := chosen["config"]
	if !custom {
		path = defaults["config"]
	}
	if path == "" {
		return errors.New("empty config path")
	}
	file, err := readSettings(path, custom)
	if err != nil {
		return err
	}
	values := merge(defaults, file, chosen)
	if values["image-project"] == "" && values["state-dir"] == "" {
		return errors.New("empty state directory")
	}
	fingerprintData, _ := json.Marshal(file)
	fingerprint := fmt.Sprintf("%x", sha256.Sum256(append([]byte(path+"\x00"), fingerprintData...)))
	if values["image-project"] == "" {
		saved, prior, err := loadActivatedSettings(cmd.Context(), values, path)
		if err != nil {
			return err
		}
		if prior == fingerprint {
			file = nil
		}
		values = merge(defaults, saved, file, chosen)
	}
	values["config"] = path
	values["settings-source"] = fingerprint
	if _, ok := chosen["offset"]; ok {
		values["offset-explicit"] = "true"
	}
	if err := values.validate(action); err != nil {
		return err
	}
	return execute(cmd, action, args, values)
}

func storeOptions(values settings, readonly bool) gce.StoreOptions {
	size := values.int64("log-max-bytes")
	compress := values.boolean("log-compress")
	return gce.StoreOptions{LogAge: values.duration("log-max-age"), LogBytes: &size, Compress: &compress, ReadOnly: readonly, JournalDirectory: values["log-directory"]}
}

func loadActivatedSettings(ctx context.Context, values settings, path string) (settings, string, error) {
	store, err := gce.OpenStore(values["state-dir"], gce.StoreOptions{ReadOnly: true, JournalDirectory: values["log-directory"]})
	if errors.Is(err, os.ErrNotExist) {
		return nil, "", nil
	}
	if err != nil {
		return nil, "", err
	}
	defer store.Close()
	generation, err := store.Catalog(ctx)
	if err != nil || len(generation.Settings) == 0 {
		return nil, "", err
	}
	settings, err := fromCatalog(generation.Settings, filepath.Dir(path))
	return settings, generation.SettingsSource, err
}

func run(cmd *cobra.Command, action string, args []string, values settings) error {
	switch action {
	case "server":
		return serve(cmd, values)
	case "setup", "upgrade":
		return prepare(cmd, values)
	default:
		if values["image-project"] != "" || action == "clean" {
			return inspectCloud(cmd, action, args, values)
		}
		return inspect(cmd, action, args, values)
	}
}

func scope(values settings) gce.Scope {
	return gce.Scope{Project: values["project"], ProjectNumber: values["project-number"], Zone: values["zone"], Subnet: values["subnet"], GuestAccount: values["guest-account"]}
}

func printJSON(writer io.Writer, value any) error { return json.NewEncoder(writer).Encode(value) }

func printRows(cmd *cobra.Command, action string, value any) error {
	switch rows := value.(type) {
	case imageReport:
		if err := printRows(cmd, action, rows.Images); err != nil {
			return err
		}
		if failure := rows.LastFailure; failure != nil {
			stage := failure.Stage
			if failure.Base != "" {
				stage += " " + failure.Base
			}
			reason := failure.Reason
			if failure.CleanupFailed {
				reason += "; candidate cleanup could not be confirmed"
			}
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "last preparation failed at %s (%s): %s\n", failure.At.Format(time.RFC3339), stage, reason)
			return err
		}
		return nil
	case []gce.VerifiedImage:
		for _, image := range rows {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\n", image.Base, image.Machine, image.Image.ID, image.Commit); err != nil {
				return err
			}
		}
		return nil
	case []gce.Attempt:
		for _, attempt := range rows {
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%s\t%s\n", attempt.LaunchID, attempt.Job.TenantID, attempt.Job.JobID, attempt.Status); err != nil {
				return err
			}
		}
		return nil
	case gce.Attempt:
		exit := "unknown"
		if rows.ExitCode != nil {
			exit = fmt.Sprint(*rows.ExitCode)
		} else if rows.ExitSignal != 0 {
			exit = fmt.Sprintf("unknown (signal %d)", rows.ExitSignal)
		}
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s: %s; process exit %s\n", rows.LaunchID, rows.Status, exit); err != nil {
			return err
		}
	}
	return printJSON(cmd.OutOrStdout(), value)
}

func parseSince(text string, now time.Time) (time.Time, error) {
	if text == "" {
		return time.Time{}, nil
	}
	if timestamp, err := time.Parse(time.RFC3339, text); err == nil {
		return timestamp, nil
	}
	if duration, err := time.ParseDuration(text); err == nil && duration >= 0 {
		return now.Add(-duration), nil
	}
	return time.Time{}, errors.New("--since must be an RFC3339 timestamp or nonnegative duration")
}
