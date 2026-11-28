package main

import (
	"fmt"
	"io"
	"os"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/config"
	"github.com/charlesrobsampson/rig/internal/docker"
)

func newPsCmd(a *app) *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "ps",
		Short: "List rig's containers: what each is, its ticket, phase, agent state, processes, memory and cost",
		Long: `List the containers rig runs for this vessel, or for every vessel with --all.

VESSEL, TICKET, ROLE (coder, reviewer, tester, service, dependency, egress), TITLE and
PHASE say what a container is: Docker's own labels (docker ps shows them too; see
docs/formats.md for a --format line), with the TITLE and PHASE the vessel's ticket has
now. AGENT is working, idle or exited for an agent's container. PIDS and MEM are what
"docker stats --no-stream" reports, COST is what the agent's harness reports, UP is how
long the container has been running. A dash is "not measured".

--all asks every registered vessel whose daemon runs, and says which do not.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			results, notes, err := a.psResults(cmd, all)
			if err != nil {
				return err
			}
			for _, n := range notes {
				fmt.Fprintln(cmd.ErrOrStderr(), n)
			}
			if !all {
				if a.json {
					return printJSON(cmd.OutOrStdout(), results[0])
				}
				writePsTable(cmd.OutOrStdout(), results[0].Containers)
				return nil
			}
			var rows []api.PsRow
			for _, r := range results {
				rows = append(rows, r.Containers...)
			}
			if a.json {
				return printJSON(cmd.OutOrStdout(), api.PsResult{Containers: nonNil(rows)})
			}
			writePsTable(cmd.OutOrStdout(), rows)
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "every registered vessel's containers, not only this vessel's")
	return cmd
}

func nonNil(rows []api.PsRow) []api.PsRow {
	if rows == nil {
		return []api.PsRow{}
	}
	return rows
}

// ownVessel is the name this app's vessel goes by in container names and labels: the
// one chosen by name, else the fleet's entry for the config in use, else "default".
func (a *app) ownVessel() string {
	if a.vesselName != "" {
		return a.vesselName
	}
	path := a.configPath
	if path == "" {
		path = os.Getenv("RIG_CONFIG")
	}
	if path != "" {
		if fleet, user, err := loadFleet(); err == nil {
			for _, h := range fleet.All(user) {
				if h.Config == path {
					return h.Name
				}
			}
		}
	}
	return config.DefaultVessel
}

// psResults asks the daemon of this vessel for its containers; with all, also the
// daemon of every other registered vessel that runs (the others are named in notes).
func (a *app) psResults(cmd *cobra.Command, all bool) ([]api.PsResult, []string, error) {
	ask := func(app *app, autostart bool) (api.PsResult, error) {
		c, err := app.connect(cmd.Context(), autostart)
		if err != nil {
			return api.PsResult{}, err
		}
		defer c.Close()
		var res api.PsResult
		err = c.Call(cmd.Context(), api.MethodDockerPs, nil, &res)
		return res, err
	}
	if !all {
		res, err := ask(a, true)
		if err != nil {
			return nil, nil, err
		}
		res.Containers = nonNil(res.Containers)
		return []api.PsResult{res}, nil, nil
	}
	fleet, user, err := loadFleet()
	if err != nil {
		return nil, nil, err
	}
	var results []api.PsResult
	var notes []string
	for _, h := range visibleVessels(fleet, user) {
		sub := *a
		sub.configPath, sub.vesselName = h.Config, h.Name
		res, err := ask(&sub, false)
		if err != nil {
			notes = append(notes, fmt.Sprintf("%s: %v", h.Name, err))
			continue
		}
		results = append(results, res)
	}
	return results, notes, nil
}

func writePsTable(w io.Writer, rows []api.PsRow) {
	if len(rows) == 0 {
		fmt.Fprintln(w, "no rig containers")
		return
	}
	tw := tabwriter.NewWriter(w, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "VESSEL\tTICKET\tROLE\tTITLE\tPHASE\tAGENT\tPIDS\tMEM\tCOST\tUP")
	for _, r := range rows {
		cell := func(s string) string {
			if s == "" {
				return "-"
			}
			return s
		}
		pids, mem, cost, up := "-", "-", "-", "-"
		if r.Pids != nil {
			pids = fmt.Sprint(*r.Pids)
		}
		if r.MemBytes != nil {
			mem = psBytes(*r.MemBytes)
		}
		if r.CostUSD != nil {
			cost = fmt.Sprintf("$%.2f", *r.CostUSD)
		}
		if r.UpSeconds != nil {
			up = psDuration(time.Duration(*r.UpSeconds) * time.Second)
		}
		title := r.Title
		if rs := []rune(title); len(rs) > 40 {
			title = string(rs[:39]) + "…"
		}
		role := r.Role
		switch {
		case r.Service == "":
		case r.Role == docker.RoleService || r.Role == docker.RoleDependency,
			r.Role == docker.RoleCoder && strings.HasSuffix(r.Container, "-"+r.Service): // which of several
			role += ":" + r.Service
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", cell(r.Vessel), r.Ticket, role, cell(title), cell(r.Phase), cell(r.Agent), pids, mem, cost, up)
	}
	tw.Flush()
}

func psBytes(n int64) string {
	if n >= 1<<30 {
		return fmt.Sprintf("%.1fGiB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%.0fMiB", float64(n)/(1<<20))
}

func psDuration(d time.Duration) string {
	switch {
	case d >= 48*time.Hour:
		return fmt.Sprintf("%dd", int(d.Hours())/24)
	case d >= time.Hour:
		return fmt.Sprintf("%dh%dm", int(d.Hours()), int(d.Minutes())%60)
	case d >= time.Minute:
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	return fmt.Sprintf("%ds", int(d.Seconds()))
}
