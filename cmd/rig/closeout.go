package main

import (
	"errors"
	"fmt"
	"io"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/charlesrobsampson/rig/internal/api"
)

func newCloseoutCmd(a *app) *cobra.Command {
	var p api.CloseoutParams
	cmd := &cobra.Command{
		Use:   "closeout <ticket-id> | --all-done",
		Short: "Keep only the record of a finished ticket: remove what can be rebuilt",
		Long: `Close out a finished (done or abandoned) ticket. Its containers, networks and
checkouts go (work still held in a checkout blocks it, as in rig stop), and so do each
agent's plugins, caches and backups. Kept: plan.md, tasks.md, pr.md, the review and
tester results, the timeline, the journal, the messages, the stats and the transcripts,
with closeout.json saying when it was closed and how many bytes that freed.

Transcripts stay as written for 30 days after the ticket finished, are then gzipped,
and a year after it finished are deleted, the ticket's tokens, cost and time being kept
in closeout.json so no total changes (closeout.transcripts_raw_days and
transcripts_keep_days in the config). Running closeout again applies those periods.

Then the rig images no container uses and no open ticket needs are removed, except the
newest of each kind, and the Docker build cache is cut down to closeout.build_cache_keep_gb
(default 10). Images that are not rig's are never touched.

--all-done does every finished ticket (the backlog), and applies the periods to those
already closed. --dry-run lists what would go and the bytes, and changes nothing.`,
		Args: usageArgs(cobra.MaximumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 {
				p.ID = args[0]
			}
			if (p.ID == "") == !p.AllDone {
				return usageError(errors.New("name one ticket, or use --all-done"))
			}
			c, err := a.connect(cmd.Context(), true)
			if err != nil {
				return err
			}
			defer c.Close()
			var res api.CloseoutResult
			if err := c.Call(cmd.Context(), api.MethodTicketCloseout, p, &res); err != nil {
				return err
			}
			if a.json {
				return printJSON(cmd.OutOrStdout(), res)
			}
			writeCloseout(cmd.OutOrStdout(), res)
			return nil
		},
	}
	cmd.Flags().BoolVar(&p.AllDone, "all-done", false, "close out every finished ticket, and apply the transcript periods to the closed ones")
	cmd.Flags().BoolVar(&p.DryRun, "dry-run", false, "list what would go and the bytes, change nothing")
	return cmd
}

func writeCloseout(w io.Writer, res api.CloseoutResult) {
	verb := "freed"
	if res.DryRun {
		verb = "would free"
	}
	if len(res.Tickets) > 0 {
		tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
		fmt.Fprintln(tw, "TICKET\tSTATUS\tBEFORE\tAFTER\tNOTE")
		for _, t := range res.Tickets {
			note := t.Error
			switch {
			case t.Compressed > 0:
				note = fmt.Sprintf("%d transcripts gzipped", t.Compressed)
			case t.Deleted > 0:
				note = fmt.Sprintf("%d transcripts deleted", t.Deleted)
			}
			fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", t.ID, t.Status, humanBytes(t.BytesBefore), humanBytes(t.BytesAfter), note)
			if res.DryRun {
				for _, r := range t.Removed {
					fmt.Fprintf(tw, "\t\t\t\twould remove %s\n", r)
				}
			}
		}
		tw.Flush()
	}
	for _, img := range res.Images {
		fmt.Fprintf(w, "image %s (%s)\n", img.Ref, humanBytes(img.Bytes))
	}
	if c := res.BuildCache; c != nil {
		fmt.Fprintf(w, "build cache %s -> %s\n", humanBytes(c.Before), humanBytes(c.After))
	}
	for _, e := range res.Errors {
		fmt.Fprintf(w, "not done: %s\n", e)
	}
	fmt.Fprintf(w, "%s %s\n", verb, humanBytes(res.BytesFreed))
}

func newGCCmd(a *app) *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "gc",
		Short: "Disk use per vessel: tickets, images and the Docker build cache",
		Long: `Report what this vessel's tickets, its images and Docker's build cache use, for
telling when to run rig closeout. --all reports every registered vessel whose daemon
runs. Nothing is removed.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, args []string) error {
			targets := []*app{a}
			var notes []string
			if all {
				fleet, user, err := loadFleet()
				if err != nil {
					return err
				}
				targets = nil
				for _, h := range visibleVessels(fleet, user) {
					sub := *a
					sub.configPath, sub.vesselName = h.Config, h.Name
					targets = append(targets, &sub)
				}
			}
			var results []api.GCResult
			for _, t := range targets {
				c, err := t.connect(cmd.Context(), !all)
				if err != nil {
					if !all {
						return err
					}
					notes = append(notes, fmt.Sprintf("%s: %v", t.ownVessel(), err))
					continue
				}
				var res api.GCResult
				err = c.Call(cmd.Context(), api.MethodDaemonGC, nil, &res)
				c.Close()
				if err != nil {
					return err
				}
				res.Vessel = t.ownVessel()
				results = append(results, res)
			}
			if a.json {
				return printJSON(cmd.OutOrStdout(), results)
			}
			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 4, 2, ' ', 0)
			fmt.Fprintln(tw, "VESSEL\tOPEN TICKETS\tCLOSED TICKETS\tIMAGES\tDOCKER IMAGES\tBUILD CACHE")
			for _, r := range results {
				fmt.Fprintf(tw, "%s\t%d (%s)\t%d (%s)\t%d (%s)\t%s\t%s\n", r.Vessel, r.Tickets.Open, humanBytes(r.Tickets.OpenBytes), r.Tickets.Closed, humanBytes(r.Tickets.ClosedBytes), r.Images.Count, humanBytes(r.Images.Bytes), humanBytes(r.DockerImageBytes), humanBytes(r.BuildCacheBytes))
			}
			tw.Flush()
			for _, r := range results {
				for _, w := range r.Warnings {
					fmt.Fprintf(cmd.ErrOrStderr(), "%s: %s\n", r.Vessel, w)
				}
			}
			for _, n := range notes {
				fmt.Fprintln(cmd.ErrOrStderr(), n)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "every registered vessel, not only this one")
	return cmd
}

func humanBytes(n int64) string {
	const unit = 1000
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %cB", float64(n)/float64(div), "kMGT"[exp])
}
