package main

import (
	"context"
	"fmt"
	"io"
	"os"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/config"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/docker/dockercli"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/registry"
	"github.com/charlesrobsampson/rig/internal/state"
)

// psRow is one container in `rig ps`. Pointers are absent (not zero) when not measured.
type psRow struct {
	Vessel    string   `json:"vessel"`
	Ticket    string   `json:"ticket"`
	Role      string   `json:"role"`
	Service   string   `json:"service,omitempty"`
	Title     string   `json:"title"`
	Phase     string   `json:"phase,omitempty"`
	Agent     string   `json:"agent,omitempty"`
	Container string   `json:"container"`
	State     string   `json:"state"`
	Pids      *int     `json:"pids,omitempty"`
	MemBytes  *int64   `json:"mem_bytes,omitempty"`
	CostUSD   *float64 `json:"cost_usd,omitempty"`
	UpSeconds *int64   `json:"up_seconds,omitempty"`
}

func newPsCmd(a *app) *cobra.Command {
	var all bool
	cmd := &cobra.Command{
		Use:   "ps",
		Short: "List rig's containers: what each is, its ticket, phase, agent state, processes, memory and cost",
		Long: `List the containers rig runs for this vessel, or for every vessel with --all.

VESSEL, TICKET, ROLE (coder, reviewer, tester, service, dependency, egress), TITLE and
PHASE say what a container is: Docker's own labels (docker ps shows them too; see
docs/formats.md for a --format line), with the PHASE and TITLE rig has now when the
vessel's tickets can be read (the label holds the phase the container was made in).
AGENT is working, idle or exited for an agent's container. PIDS and MEM are what
"docker stats --no-stream" reports, COST is what the agent's harness reports, UP is how
long the container has been running. A dash is "not measured". No daemon is started.`,
		Args: usageArgs(cobra.NoArgs),
		RunE: func(cmd *cobra.Command, _ []string) error {
			rows, err := a.psRows(cmd.Context(), all)
			if err != nil {
				return err
			}
			if a.json {
				if rows == nil {
					rows = []psRow{}
				}
				return printJSON(cmd.OutOrStdout(), rows)
			}
			writePsTable(cmd.OutOrStdout(), rows)
			return nil
		},
	}
	cmd.Flags().BoolVar(&all, "all", false, "every vessel's containers, not only this vessel's")
	return cmd
}

func (a *app) dockerClient() docker.Docker {
	if a.deps.docker != nil {
		return a.deps.docker
	}
	return dockercli.New(dockercli.Options{})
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

func (a *app) psRows(ctx context.Context, all bool) ([]psRow, error) {
	dk := a.dockerClient()
	list, err := dk.ListContainers(ctx, map[string]string{docker.LabelTicket: ""})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	own := a.ownVessel()
	if !all {
		g, err := a.global()
		if err != nil {
			return nil, err
		}
		kept := list[:0:0]
		for _, c := range list {
			if c.Labels[docker.LabelHome] == g.Paths.Home {
				kept = append(kept, c)
			}
		}
		list = kept
	}
	tickets := map[string]map[string]api.TicketSummary{} // by vessel
	lookup := func(vessel string) map[string]api.TicketSummary {
		if t, ok := tickets[vessel]; ok {
			return t
		}
		t := a.vesselSummaries(ctx, vessel, own)
		tickets[vessel] = t
		return t
	}
	var rows []psRow
	for _, c := range list {
		vessel := c.Labels[docker.LabelVessel]
		if vessel == "" && !all {
			vessel = own // made before containers carried the vessel
		}
		row := psRow{Vessel: vessel, Ticket: c.Labels[docker.LabelTicket], Service: c.Labels[docker.LabelService],
			Title: c.Labels[docker.LabelTitle], Phase: c.Labels[docker.LabelPhase], Container: c.Name, State: string(c.State)}
		row.Role = psRole(c.Labels)
		var sum *api.TicketSummary
		if vessel != "" {
			if t, ok := lookup(vessel)[row.Ticket]; ok {
				sum = &t
			}
		}
		if sum != nil {
			if sum.Title != "" {
				row.Title = sum.Title
			}
			if sum.Phase != "" {
				row.Phase = string(sum.Phase)
			}
		}
		if docker.IsAgentRole(row.Role) {
			row.Agent = "exited"
			if c.State == docker.StateRunning {
				row.Agent = "-"
				if sum != nil {
					for _, s := range sum.Services {
						if s.Name == row.Service {
							row.CostUSD = s.CostUSD
							if s.AgentState != "" {
								row.Agent = string(s.AgentState)
							}
						}
					}
				}
			}
		}
		if c.State == docker.StateRunning {
			if st, err := dk.ContainerStats(ctx, c.ID); err == nil {
				row.Pids, row.MemBytes = &st.Pids, &st.MemBytes
			}
			if !c.Started.IsZero() {
				up := int64(a.now().Sub(c.Started).Seconds())
				if up < 0 {
					up = 0
				}
				row.UpSeconds = &up
			}
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		x, y := rows[i], rows[j]
		if x.Vessel != y.Vessel {
			return x.Vessel < y.Vessel
		}
		if x.Ticket != y.Ticket {
			return x.Ticket < y.Ticket
		}
		if x.Role != y.Role {
			return x.Role < y.Role
		}
		return x.Container < y.Container
	})
	return rows, nil
}

// psRole is the role of a container as it is shown: a container made before the roles
// were split has "agent" (a reviewer or tester by its service) or "proxy".
func psRole(labels map[string]string) string {
	switch role := labels[docker.LabelRole]; role {
	case docker.RoleAgent:
		switch labels[docker.LabelService] {
		case domain.ReviewerService:
			return docker.RoleReviewer
		case domain.TesterService:
			return docker.RoleTester
		}
		return docker.RoleCoder
	case docker.RoleProxy:
		return docker.RoleEgress
	default:
		return role
	}
}

// vesselSummaries reads a vessel's tickets without starting its daemon: from the
// daemon when it runs, else from the ticket files. Nothing readable is an empty map.
func (a *app) vesselSummaries(ctx context.Context, vessel, own string) map[string]api.TicketSummary {
	target := *a
	switch {
	case vessel == own:
	default:
		found := false
		if fleet, user, err := loadFleet(); err == nil {
			for _, h := range fleet.All(user) {
				if h.Name == vessel {
					target.configPath, target.vesselName, found = h.Config, h.Name, true
				}
			}
		}
		if !found {
			return nil
		}
	}
	out := map[string]api.TicketSummary{}
	if c, err := target.connect(ctx, false); err == nil {
		defer c.Close()
		var res api.TicketListResult
		if err := c.Call(ctx, api.MethodTicketList, nil, &res); err == nil {
			for _, t := range res.Tickets {
				out[t.ID] = t
			}
			return out
		}
	}
	g, err := target.global()
	if err != nil {
		return nil
	}
	if tickets, err := registry.New(g.TicketsDir(), state.NewManager(a.deps.clock)).List(); err == nil {
		for _, t := range tickets {
			out[t.ID] = t
		}
	}
	return out
}

func writePsTable(w io.Writer, rows []psRow) {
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
	const mi = 1 << 20
	if n >= 1<<30 {
		return fmt.Sprintf("%.1fGiB", float64(n)/(1<<30))
	}
	return fmt.Sprintf("%.0fMiB", float64(n)/mi)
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
