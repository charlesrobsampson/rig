package lifecycle

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/harness"
	"github.com/charlesrobsampson/rig/internal/journal"
	"github.com/charlesrobsampson/rig/internal/policy"
	"github.com/charlesrobsampson/rig/internal/state"
	"github.com/charlesrobsampson/rig/internal/timeline"
)

// RelaunchGuard is how soon after a relaunch a second loss of the same agent is left
// for a person: relaunching it again would loop.
const RelaunchGuard = time.Minute

// LostKind is the journal record kind (and event) for a lost agent; RestartedKind and
// RestartFailedKind are the records of what became of it.
const (
	LostKind          = "agent.lost"
	RestartedKind     = "agent.restarted"
	RestartFailedKind = "agent.restart_failed"
)

const (
	lostMessage = "Your terminal was lost (Docker or rig was restarted) and you have been relaunched. Read plan.md, tasks.md and `git status`, then carry on from where you were."
	// lostMidTurn is added for an agent that was working when it was lost: its last
	// edits may not be committed.
	lostMidTurn = " You were in the middle of a turn: check `git status` for uncommitted work first."
)

// restartMessage is the one line typed to a relaunched agent.
func restartMessage(midTurn bool) string {
	if midTurn {
		return lostMessage + lostMidTurn
	}
	return lostMessage
}

// AgentsLost records agents the reconciler found gone (a container that exited, a
// terminal that went away) while their ticket was in use and no stop was asked. Each is
// marked lost in state.json, journaled as agent.lost with what rig does about it, and,
// when restart_agents is auto and the agent was not just relaunched, relaunched. It
// returns the services relaunched.
func (m *Manager) AgentsLost(ctx context.Context, ticket string, losses []api.AgentLoss) []string {
	toRelaunch := m.markLost(ticket, losses)
	if len(toRelaunch) == 0 {
		return nil
	}
	res, err := m.relaunch(ctx, ticket, toRelaunch)
	if err != nil {
		for _, s := range toRelaunch {
			m.journalNote(ticket, s, RestartFailedKind, err.Error(), nil)
		}
		return nil
	}
	var done []string
	for _, a := range res {
		if a.Error == "" {
			done = append(done, a.Service)
		}
	}
	return done
}

// markLost records the losses and returns the services to relaunch now.
func (m *Manager) markLost(ticket string, losses []api.AgentLoss) (toRelaunch []string) {
	l, unlock, err := m.begin(ticket)
	if err != nil {
		return nil
	}
	defer unlock()
	if l.state.Phase == domain.PhaseDone {
		return nil
	}
	now := m.opts.Clock.Now().UTC()
	for _, loss := range losses {
		svc, ok := findService(l.ticket, loss.Service)
		ss := l.state.Services[loss.Service]
		live := ss.Status == domain.ServiceProvisioned || ss.Status == domain.ServiceRunning || ss.Status == domain.ServiceError
		if !ok || !live || ss.Agent.PaneID == "" || !ss.Agent.LostAt.IsZero() {
			continue // stopped, or already recorded since the reconciler looked
		}
		eff := policy.Resolve(m.opts.Global, l.ticket, svc, policy.Flags{})
		action := "asked"
		switch {
		case eff.RestartAgents == domain.RestartOff:
			action = "none"
		case eff.RestartAgents == domain.RestartAuto && !m.recentlyRelaunched(ticket, loss.Service, now):
			action = "relaunched"
		}
		err := m.opts.States.Update(l.statePath, func(s *state.State) error {
			cur := s.Services[loss.Service]
			cur.Agent.LostAt, cur.Agent.LostMidTurn, cur.Agent.LostReason = now, loss.MidTurn, loss.Reason
			s.Services[loss.Service] = cur
			return nil
		})
		if err != nil {
			continue
		}
		data := api.AgentLostData{Reason: loss.Reason, MidTurn: loss.MidTurn, Action: action}
		m.journalNote(ticket, loss.Service, LostKind, "the agent was lost: "+loss.Reason, data)
		m.publish(api.EventAgentLost, ticket, loss.Service, data)
		m.note(l.dir, timeline.JournalRecorded, "rig", loss.Service, timeline.JournalRecordedData{Kind: LostKind, Text: timeline.Excerpt(loss.Reason)})
		if action == "relaunched" {
			toRelaunch = append(toRelaunch, loss.Service)
		}
	}
	return toRelaunch
}

func (m *Manager) recentlyRelaunched(ticket, service string, now time.Time) bool {
	m.relaunchMu.Lock()
	defer m.relaunchMu.Unlock()
	at, ok := m.relaunched[ticket+"/"+service]
	return ok && now.Sub(at) < RelaunchGuard
}

func findService(t domain.Ticket, name string) (domain.Service, bool) {
	for _, s := range t.Services {
		if s.Name == name {
			return s, true
		}
	}
	return domain.Service{}, false
}

// journalNote appends a rig record to the ticket's journal; a journal that cannot be
// written never fails the change that was made.
func (m *Manager) journalNote(ticket, service, kind, text string, data any) {
	r := api.JournalRecord{At: m.opts.Clock.Now().UTC(), Ticket: ticket, Service: service, Source: api.JournalSourceRig, Kind: kind, Text: text}
	if data != nil {
		r.Data, _ = json.Marshal(data)
	}
	if err := journal.Append(m.dirOf(ticket), r); err != nil {
		return
	}
	m.publish(api.EventAgentRecord, ticket, service, api.AgentRecordData{Kind: kind, Text: text})
}

func (m *Manager) dirOf(ticket string) string { return filepath.Join(m.opts.Dir, ticket) }

// RestartAgents relaunches lost agents by hand (rig restart-agents): those of one ticket,
// or of every ticket that has some. A ticket that is stopped or done has none.
func (m *Manager) RestartAgents(ctx context.Context, p api.AgentRestartParams) (api.AgentRestartResult, error) {
	res := api.AgentRestartResult{Agents: []api.AgentRestarted{}}
	tickets := []string{p.Ticket}
	if p.All {
		tickets = nil
		entries, _ := os.ReadDir(m.opts.Dir)
		for _, e := range entries {
			if e.IsDir() && domain.IsTicketDir(e.Name()) {
				tickets = append(tickets, e.Name())
			}
		}
	} else if p.Ticket == "" {
		return res, invalid("say which ticket, or use --all")
	}
	for _, id := range tickets {
		lost, err := m.lostServices(id, p.Service)
		if err != nil {
			if p.All {
				continue // one ticket that cannot be read must not stop the others
			}
			return res, err
		}
		if len(lost) == 0 {
			if p.All {
				continue
			}
			return res, &api.Error{Code: api.CodeConflict, Message: fmt.Sprintf("ticket %q has no lost agent to relaunch (an agent is found lost within a minute of its container or terminal going away; a stopped or done ticket has none)", id)}
		}
		got, err := m.relaunch(ctx, id, lost)
		res.Agents = append(res.Agents, got...)
		if err != nil {
			res.Agents = append(res.Agents, api.AgentRestarted{Ticket: id, Error: err.Error()})
		}
	}
	return res, nil
}

// lostServices are a ticket's services recorded as lost (optionally only one).
func (m *Manager) lostServices(ticket, service string) ([]string, error) {
	l, unlock, err := m.begin(ticket)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if service != "" {
		if _, ok := findService(l.ticket, service); !ok {
			return nil, &api.Error{Code: api.CodeNotFound, Message: fmt.Sprintf("ticket %q has no service %q", ticket, service)}
		}
	}
	if l.state.Phase == domain.PhaseDone {
		return nil, nil
	}
	var out []string
	for _, svc := range l.ticket.Services {
		if ss := l.state.Services[svc.Name]; !ss.Agent.LostAt.IsZero() && (service == "" || service == svc.Name) {
			out = append(out, svc.Name)
		}
	}
	return out, nil
}

// relaunch starts the given lost agents again, each resuming its session when the
// agent's configuration directory holds one, and types the one line telling it what
// happened. It is a start of the ticket that launches only those agents, so the
// containers and network an exit took away come back first.
func (m *Manager) relaunch(ctx context.Context, ticket string, services []string) ([]api.AgentRestarted, error) {
	l, unlock, err := m.begin(ticket)
	if err != nil {
		return nil, err
	}
	if l.state.Phase == domain.PhaseDone {
		unlock()
		return nil, &api.Error{Code: api.CodeConflict, Message: fmt.Sprintf("ticket %q is done", ticket)}
	}
	only := map[string]string{}
	midTurn := map[string]bool{}
	var sandbox domain.Sandbox
	for _, name := range services {
		svc, ok := findService(l.ticket, name)
		ss := l.state.Services[name]
		live := ss.Status == domain.ServiceProvisioned || ss.Status == domain.ServiceRunning || ss.Status == domain.ServiceError
		if !ok || !live {
			continue // stopped since: a stopped ticket is never relaunched
		}
		only[name] = harness.LatestSession(agentConfigDir(l.dir, name))
		midTurn[name] = ss.Agent.LostMidTurn
		// a ticket started with --sandbox host keeps its agents on the host
		if want := kindFor(policy.Resolve(m.opts.Global, l.ticket, svc, policy.Flags{}).Sandbox); ss.Checkout.Kind != "" && ss.Checkout.Kind != want {
			sandbox = map[domain.CheckoutKind]domain.Sandbox{domain.CheckoutWorktree: domain.SandboxHost, domain.CheckoutClone: domain.SandboxContainer}[ss.Checkout.Kind]
		}
	}
	unlock()
	if len(only) == 0 {
		return nil, nil
	}

	started, err := m.start(ctx, api.TicketStartParams{ID: ticket, Sandbox: sandbox}, only)
	if err != nil {
		return nil, err
	}
	var out []api.AgentRestarted
	for _, a := range started.Agents {
		r := api.AgentRestarted{Ticket: ticket, Service: a.Service, Resumed: only[a.Service] != "", Error: a.Error}
		switch {
		case a.Error != "":
		case !a.Launched:
			r.Error = firstNonEmptyString(a.Note, "the agent was not launched")
		default:
			m.relaunchMu.Lock()
			m.relaunched[ticket+"/"+a.Service] = m.opts.Clock.Now()
			m.relaunchMu.Unlock()
			how := "with its session resumed"
			if !r.Resumed {
				how = "fresh (no earlier session was found to resume)"
			}
			m.journalNote(ticket, a.Service, RestartedKind, "the agent was relaunched "+how, nil)
			m.deliver(ticket, a.Service, restartMessage(midTurn[a.Service]))
		}
		if r.Error != "" {
			m.journalNote(ticket, a.Service, RestartFailedKind, r.Error, nil)
		}
		out = append(out, r)
	}
	slices.SortFunc(out, func(a, b api.AgentRestarted) int { return strings.Compare(a.Service, b.Service) })
	return out, nil
}
