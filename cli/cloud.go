package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	gce "github.com/colony-2/pulse-gce"
	api "github.com/colony-2/pulse-provider-api"
	"github.com/spf13/cobra"
)

func inspectCloud(cmd *cobra.Command, action string, args []string, values settings) error {
	project := values["image-project"]
	if project == "" {
		return errors.New("clean requires --image-project")
	}
	ctx := cmd.Context()
	compute, err := gce.NewADCCompute(ctx)
	if err != nil {
		return err
	}
	if action == "images" || action == "clean" {
		if action == "images" {
			images, err := compute.DiscoverImages(ctx, project, scope(values), values["owner"])
			if err != nil {
				return err
			}
			if values.boolean("json") {
				return printJSON(cmd.OutOrStdout(), images)
			}
			return printRows(cmd, action, images)
		}
		var approval gce.ImageDeletionApproval
		apply := values.boolean("apply")
		if apply {
			file, err := os.Open(values["deletion-approval"])
			if err != nil {
				return errors.New("apply requires a reviewed deletion approval file")
			}
			defer file.Close()
			decoder := json.NewDecoder(io.LimitReader(file, 16<<10))
			decoder.DisallowUnknownFields()
			if decoder.Decode(&approval) != nil || !errors.Is(decoder.Decode(new(any)), io.EOF) || approval.TargetProjectNumber != values["image-project-number"] {
				return errors.New("invalid deletion approval or target project number mismatch")
			}
		}
		results, err := compute.CleanImages(ctx, project, scope(values), values["owner"], apply, approval)
		if results == nil {
			return err
		}
		return errors.Join(printJSON(cmd.OutOrStdout(), results), err)
	}
	inspector, err := compute.CloudInspector(scope(values), values["owner"], values["serial-view"], values["preemption-view"])
	if err != nil {
		return err
	}
	if action == "logs" {
		launch := values["launch-id"]
		if len(args) != 0 {
			if launch != "" && launch != args[0] {
				return errors.New("conflicting launch IDs")
			}
			launch = args[0]
		}
		if values["offset-explicit"] != "" || values["stream"] != "" {
			return errors.New("cloud diagnostics have no worker-byte offsets or raw output streams")
		}
		query := api.LaunchLogRequest{LaunchID: launch}
		if !values.boolean("json") {
			fmt.Fprintln(cmd.ErrOrStderr(), "Cloud diagnostics are redacted and incomplete; absence does not show non-execution.")
		}
		for {
			page, err := inspector.GetLaunchLog(ctx, query)
			if err != nil {
				return err
			}
			if values.boolean("json") {
				if err := printJSON(cmd.OutOrStdout(), page); err != nil {
					return err
				}
			} else {
				for _, record := range page.Records {
					if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s %s", record.Timestamp.Format(time.RFC3339), record.Data); err != nil {
						return err
					}
				}
			}
			query.PageToken = page.NextPageToken
			if page.HasMore {
				continue
			}
			if !values.boolean("follow") {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(values.duration("poll-interval")):
			}
		}
	}
	if values["tenant"] != "" || values["job"] != "" || values["since"] != "" {
		return errors.New("cloud inventory does not retain job or launch history")
	}
	query := api.ListRequest{}
	if action == "show" {
		query.LaunchID = args[0]
	}
	limit := values.integer("limit")
	workers := []api.Instance{}
	for {
		page, err := inspector.List(ctx, query)
		if err != nil {
			return err
		}
		workers = append(workers, page.Items...)
		if action == "launches" && limit > 0 && len(workers) >= limit {
			workers = workers[:limit]
			break
		}
		if page.NextPageToken == "" {
			break
		}
		query.PageToken = page.NextPageToken
	}
	if action == "status" {
		images, err := compute.DiscoverImages(ctx, project, scope(values), values["owner"])
		if err != nil {
			return err
		}
		return printJSON(cmd.OutOrStdout(), map[string]int{"ready_bases": len(images), "visible_workers": len(workers)})
	}
	if action == "show" && len(workers) == 0 {
		return errors.New("no visible worker for this launch")
	}
	if values.boolean("json") {
		return printJSON(cmd.OutOrStdout(), workers)
	}
	for _, worker := range workers {
		if _, err := fmt.Fprintf(cmd.OutOrStdout(), "%s\t%s\t%v\n", worker.ID, worker.State, worker.Refs); err != nil {
			return err
		}
	}
	return nil
}
