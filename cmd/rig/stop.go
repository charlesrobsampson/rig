package main

import (
	"bufio"
	"errors"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/charlesrobsampson/rig/internal/api"
)

func newStopCmd(a *app) *cobra.Command {
	var p api.TicketStopParams
	var yes bool
	cmd := &cobra.Command{
		Use:   "stop <ticket-id>",
		Short: "Tear down a ticket's checkouts without losing work",
		Long: `Stop a ticket: import each isolated clone's branch into the main repository, then
remove the checkouts. Branches are always kept.

If any service still holds work that deleting would lose (uncommitted changes, or
commits that could not be imported), nothing is removed and each service is listed.
--force discards that work instead; it asks first unless --yes is given. --keep-checkouts
imports and marks the ticket stopped but leaves the directories in place.

--discard is for a ticket whose work is not wanted (a trial run, a shakedown): nothing is
imported, the checkouts are removed whatever they hold, and the ticket's branch is
deleted from the main repository (unless it is checked out there). The ticket's directory
is kept as <id>.discarded-<time> in the tickets directory, and the id can be created
again. It asks first unless --yes is given.

--abandon ends a ticket that will not be finished: it is stopped as usual (work still
held blocks it unless --force; the branches are kept), recorded as abandoned and closed
out (see rig closeout). Stopping a ticket that is done closes it out the same way.`,
		Args: usageArgs(cobra.ExactArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			p.ID = args[0]
			switch {
			case p.Discard && p.KeepCheckouts:
				return usageError(errors.New("--discard removes the checkouts; it cannot be used with --keep-checkouts"))
			case p.Abandon && (p.Discard || p.KeepCheckouts):
				return usageError(errors.New("--abandon cannot be used with --discard or --keep-checkouts"))
			case p.Discard && !yes && !confirm(cmd, "--discard throws away all the work of "+p.ID+": its checkouts and its branch in the main repository (those ticket.yaml still names), and its containers and networks; the ticket directory is kept as "+p.ID+".discarded-<time>. Continue? [y/N] "):
				return fmt.Errorf("aborted")
			case p.Force && !p.Discard && !yes && !confirm(cmd, "--force discards uncommitted work in the checkouts of "+p.ID+". Continue? [y/N] "):
				return fmt.Errorf("aborted")
			}
			c, err := a.connect(cmd.Context(), true)
			if err != nil {
				return err
			}
			defer c.Close()
			var res api.TicketStopResult
			if err := c.Call(cmd.Context(), api.MethodTicketStop, p, &res); err != nil {
				return err
			}
			if a.json {
				return printJSON(cmd.OutOrStdout(), res)
			}
			if len(res.Services) > 0 {
				tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 0, 2, ' ', 0)
				fmt.Fprintln(tw, "SERVICE\tIMPORTED\tREMOVED\tBRANCH DELETED")
				for _, s := range res.Services {
					fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", s.Service, yesNo(s.Imported), yesNo(s.Removed), yesNo(s.BranchDeleted))
				}
				if err := tw.Flush(); err != nil {
					return err
				}
			}
			if len(res.Services) == 0 && len(res.Resources) == 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "%s is already stopped\n", p.ID)
			}
			if len(res.Ignored) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "\nignored these problems in ticket.yaml:\n  - %s\n", strings.Join(res.Ignored, "\n  - "))
			}
			if res.Unreadable != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "\ncould not read the services of %s (%s); no checkout or branch was removed\n", p.ID, res.Unreadable)
			}
			if res.Archive != "" {
				fmt.Fprintf(cmd.OutOrStdout(), "\narchived as: %s\n", res.Archive)
			}
			if ct := res.Closeout; ct != nil {
				failure := ""
				if ct.Error != "" {
					failure = " (" + ct.Error + ")"
				}
				fmt.Fprintf(cmd.OutOrStdout(), "\nclosed out: %s, %s -> %s%s\n", ct.Status, humanBytes(ct.BytesBefore), humanBytes(ct.BytesAfter), failure)
			}
			if len(res.Resources) > 0 {
				fmt.Fprintf(cmd.OutOrStdout(), "\nremoved: %s\n", strings.Join(res.Resources, ", "))
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.BoolVar(&p.Force, "force", false, "discard uncommitted and unimportable work instead of refusing")
	f.BoolVar(&p.KeepCheckouts, "keep-checkouts", false, "import and mark stopped, but leave the checkout directories")
	f.BoolVar(&p.Discard, "discard", false, "throw the work away: import nothing, remove the checkouts, delete the ticket's branch")
	f.BoolVar(&p.Abandon, "abandon", false, "end the ticket for good: stop it, then close it out (keep only its record)")
	f.BoolVar(&yes, "yes", false, "do not ask for confirmation")
	return cmd
}

func yesNo(b bool) string {
	if b {
		return "yes"
	}
	return "no"
}

// confirm asks on stderr and reads one line from stdin; anything but y or yes, including
// no input at all, is a no, so scripts must say --yes.
func confirm(cmd *cobra.Command, question string) bool {
	fmt.Fprint(cmd.ErrOrStderr(), question)
	line, _ := bufio.NewReader(cmd.InOrStdin()).ReadString('\n')
	answer := strings.ToLower(strings.TrimSpace(line))
	return answer == "y" || answer == "yes"
}
