package cli

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"time"

	gce "github.com/colony-2/pulse-gce"
	api "github.com/colony-2/pulse-provider-api"
	"github.com/spf13/cobra"
)

type imageReport struct {
	Images      []gce.VerifiedImage     `json:"images"`
	LastFailure *gce.PreparationFailure `json:"last_failure,omitempty"`
}

func inspect(cmd *cobra.Command, action string, args []string, values settings) error {
	var result any
	empty := func() error {
		switch action {
		case "status":
			result = map[string]any{"ready_bases": 0, "active": 0}
		case "images":
			result = imageReport{Images: []gce.VerifiedImage{}}
		case "launches":
			result = []gce.Attempt{}
		case "show":
			return errors.New("unknown launch")
		case "logs":
			return api.ErrLaunchLogNotFound
		}
		if values.boolean("json") {
			return printJSON(cmd.OutOrStdout(), result)
		}
		return printRows(cmd, action, result)
	}
	logID := values["launch-id"]
	if action == "logs" {
		if len(args) > 0 {
			if logID != "" && logID != args[0] {
				return errors.New("conflicting launch IDs")
			}
			logID = args[0]
		}
		if logID == "" {
			return errors.New("launch ID is required")
		}
	}
	since, err := parseSince(values["since"], time.Now())
	if err != nil {
		return err
	}
	store, err := gce.OpenStore(values["state-dir"], storeOptions(values, true))
	if errors.Is(err, os.ErrNotExist) {
		return empty()
	}
	if err != nil {
		return err
	}
	defer store.Close()
	ctx := cmd.Context()
	switch action {
	case "status":
		catalog, err := store.Catalog(ctx)
		if err != nil {
			return err
		}
		if !scopeMatches(values, catalog) {
			catalog.Images = []gce.VerifiedImage{}
		}
		attempts, err := store.Attempts(ctx, true)
		if err != nil {
			return err
		}
		stats, err := store.ArchiveStats(ctx)
		if err != nil {
			return err
		}
		result = map[string]any{"ready_bases": len(catalog.Images), "active_or_unresolved": len(attempts), "c2j_selector": catalog.Selector, "c2j_commit": catalog.Commit, "archive": stats}
	case "images":
		catalog, err := store.Catalog(ctx)
		if err != nil {
			return err
		}
		if !scopeMatches(values, catalog) {
			catalog.Images = []gce.VerifiedImage{}
		}
		failure, err := store.LastPreparationFailure(ctx, values["project"], values["zone"], values["subnet"])
		if err != nil {
			return err
		}
		result = imageReport{Images: catalog.Images, LastFailure: failure}
	case "launches":
		attempts, err := store.Attempts(ctx, false)
		if err != nil {
			return err
		}
		filtered := []gce.Attempt{}
		for _, attempt := range attempts {
			if values["tenant"] != "" && values["tenant"] != attempt.Job.TenantID || values["job"] != "" && values["job"] != attempt.Job.JobID || attempt.CreatedAt.Before(since) {
				continue
			}
			filtered = append(filtered, attempt)
			if len(filtered) == values.integer("limit") {
				break
			}
		}
		result = filtered
	case "show":
		attempt, err := store.Attempt(ctx, args[0])
		if errors.Is(err, sql.ErrNoRows) {
			return errors.New("unknown launch")
		}
		if err != nil {
			return err
		}
		diagnostics, err := store.LogStats(ctx, args[0])
		if err != nil {
			return err
		}
		if values.boolean("json") {
			return printJSON(cmd.OutOrStdout(), struct {
				gce.Attempt
				Log gce.LogStats `json:"log"`
			}{attempt, diagnostics})
		}
		if diagnostics.Incomplete {
			fmt.Fprintln(cmd.ErrOrStderr(), "log capture is incomplete")
		}
		result = attempt
	case "logs":
		return logs(ctx, cmd, store, logID, values)
	}
	if values.boolean("json") {
		return printJSON(cmd.OutOrStdout(), result)
	}
	return printRows(cmd, action, result)
}

func logs(ctx context.Context, cmd *cobra.Command, store *gce.Store, id string, values settings) error {
	offset := values.int64("offset")
	stream := values["stream"]
	warned := false
	cursor := ""
	for {
		page, entries, pruned, err := store.LogPage(ctx, api.LaunchLogRequest{LaunchID: id, PageToken: cursor})
		if err != nil {
			return err
		}
		if cursor == "" && offset < pruned {
			if values.boolean("offset-explicit") {
				return api.ErrLaunchLogCursor
			}
			offset = pruned
		}
		if page.Incomplete && !warned {
			fmt.Fprintln(cmd.ErrOrStderr(), "log capture is incomplete")
			warned = true
		}
		for _, entry := range entries {
			if entry.Source != api.LogSourceLaunch {
				dropped := offset - entry.WorkerOffset
				if dropped >= int64(len(entry.Data)) {
					continue
				}
				if dropped > 0 {
					entry.Data = entry.Data[dropped:]
					entry.WorkerOffset = offset
				}
			} else if entry.WorkerOffset < offset {
				continue
			}
			writer := cmd.OutOrStdout()
			if stream != "" {
				if entry.Source == api.LogSourceLaunch || stream != "all" && stream != string(entry.Source) {
					continue
				}
				if _, err := writer.Write(entry.Data); err != nil {
					return err
				}
			} else if values.boolean("json") {
				if err := printJSON(writer, entry); err != nil {
					return err
				}
			} else {
				if _, err := fmt.Fprintf(writer, "%s ", entry.Source.Prefix()); err != nil {
					return err
				}
				if _, err := writer.Write(entry.Data); err != nil {
					return err
				}
				if len(entry.Data) == 0 || entry.Data[len(entry.Data)-1] != '\n' {
					if _, err := fmt.Fprintln(writer); err != nil {
						return err
					}
				}
			}
		}
		cursor = page.NextPageToken
		if page.HasMore {
			continue
		}
		if page.Finalized || !values.boolean("follow") {
			return nil
		}
		timer := time.NewTimer(values.duration("poll-interval"))
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}

func scopeMatches(values settings, catalog gce.Generation) bool {
	return (values["project"] == "" || values["project"] == catalog.Project) &&
		(values["zone"] == "" || values["zone"] == catalog.Zone) &&
		(values["subnet"] == "" || values["subnet"] == catalog.Subnet)
}
