// Package psview builds the rows of `rig ps` (docker.ps): each container rig runs for
// a vessel, with what its labels say, what Docker measures and what the tickets' state
// adds.
package psview

import (
	"context"
	"fmt"
	"sort"
	"time"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/lifecycle"
)

// Build lists the containers d returns for the label rig.ticket (a scoped Docker gives
// one vessel's). tickets supplies the current title, phase, agent state and cost; a
// container whose ticket is not among them keeps what its labels say.
func Build(ctx context.Context, d docker.Docker, vessel string, tickets []api.TicketSummary, now time.Time) ([]api.PsRow, error) {
	list, err := d.ListContainers(ctx, map[string]string{docker.LabelTicket: ""})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	if dockerNow, err := d.Time(ctx); err == nil { // Started is on Docker's clock, not necessarily ours
		now = dockerNow
	}
	byID := map[string]api.TicketSummary{}
	for _, t := range tickets {
		byID[t.ID] = t
	}
	rows := []api.PsRow{}
	for _, c := range list {
		row := api.PsRow{
			Vessel: c.Labels[docker.LabelVessel], Ticket: c.Labels[docker.LabelTicket], Service: c.Labels[docker.LabelService],
			Title: c.Labels[docker.LabelTitle], Phase: c.Labels[docker.LabelPhase], Container: c.Name, State: string(c.State),
			Role: role(c.Labels),
		}
		if row.Vessel == "" {
			row.Vessel = vessel // made before containers carried the vessel
		}
		sum, known := byID[row.Ticket]
		if known {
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
				for _, s := range sum.Services {
					if known && s.Name == row.Service {
						row.CostUSD = s.CostUSD
						if s.AgentState != "" {
							row.Agent = string(s.AgentState)
						}
					}
				}
			}
		}
		if c.State == docker.StateRunning {
			if st, err := d.ContainerStats(ctx, c.ID); err == nil {
				row.Pids, row.MemBytes = &st.Pids, &st.MemBytes
			}
			if !c.Started.IsZero() {
				up := max(int64(now.Sub(c.Started).Seconds()), 0)
				row.UpSeconds = &up
			}
		}
		rows = append(rows, row)
	}
	sort.SliceStable(rows, func(i, j int) bool {
		x, y := rows[i], rows[j]
		switch {
		case x.Ticket != y.Ticket:
			return x.Ticket < y.Ticket
		case x.Role != y.Role:
			return x.Role < y.Role
		}
		return x.Container < y.Container
	})
	return rows, nil
}

// role is the role a container is shown under: a container made before the roles were
// split carries "agent" (a coder, or the reviewer or tester by its service) or "proxy".
func role(labels map[string]string) string {
	switch r := labels[docker.LabelRole]; docker.Class(r) {
	case docker.RoleAgent:
		if r == docker.RoleAgent {
			return lifecycle.AgentRole(labels[docker.LabelService])
		}
		return r
	case docker.RoleEgress:
		return docker.RoleEgress
	default:
		return r
	}
}
