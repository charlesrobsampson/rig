package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/git"
	"github.com/charlesrobsampson/rig/internal/state"
	"github.com/charlesrobsampson/rig/internal/timeline"
)

type stopTarget struct {
	svc      domain.Service
	co       git.Checkout // nil when the directory is already gone
	imported bool
}

// Stop tears a ticket down in a fixed order, never losing work silently:
//
//  1. look first: import every clone's branch into the main repository and check what
//     deleting the checkouts would lose; if work is at risk (and not forced) refuse here,
//     before anything has been touched;
//  2. agents (panes and containers), service containers and their ports, dependencies,
//     the egress proxy, any other container labelled for the ticket, then its networks;
//  3. import again (the agents have stopped, so this is their final work) and check again;
//  4. the checkouts.
//
// If a step fails the others are still tried, state.json records what is gone, and the
// error lists what failed and what remains; the checkouts are kept, since a container
// that could not be stopped may still be using them. Running stop again retries. A
// ticket that is already stopped is a no-op.
func (m *Manager) Stop(ctx context.Context, p api.TicketStopParams) (result api.TicketStopResult, err error) {
	l, unlock, err := m.beginLoad(p.ID, p.Discard)
	if err != nil {
		return api.TicketStopResult{}, err
	}
	defer unlock()
	if p.Discard {
		l.ticket.Services = dropUnsafeServices(&l)
	}
	// A discarded ticket's directory is archived once everything of it is gone, so the
	// id can be used again; it runs before the unlock.
	defer func() {
		if err != nil || !p.Discard {
			return
		}
		to, aerr := m.archive(p.ID)
		if aerr != nil {
			result, err = api.TicketStopResult{}, &api.Error{Code: api.CodeInternal, Message: fmt.Sprintf("ticket %q was discarded but its directory could not be archived: %v; stop it again with discard to retry", p.ID, aerr)}
			return
		}
		result.Archive = to
	}()
	if p.Abandon && (p.Discard || p.KeepCheckouts) {
		return api.TicketStopResult{}, invalid("abandon removes the checkouts and closes the ticket; it cannot be used with discard or keep checkouts")
	}
	result, err = m.stopLocked(ctx, l, p)
	if err == nil {
		result.Ignored, result.Unreadable = l.ignored, l.unreadable
	}
	var apiErr *api.Error
	if p.Abandon && errors.As(err, &apiErr) && apiErr.Code == api.CodeConflict && strings.Contains(apiErr.Message, "nothing to stop") {
		result, err = api.TicketStopResult{}, nil // never started: there is nothing to tear down
	}
	if err != nil || p.Discard || p.KeepCheckouts {
		return result, err
	}
	// An abandon never changes when a finished ticket finished: the retention periods
	// run from that day.
	if at, _ := finishedAt(l.state); p.Abandon && at.IsZero() {
		at := m.opts.Clock.Now()
		if err := m.opts.States.Update(l.statePath, func(s *state.State) error { s.AbandonedAt = &at; return nil }); err != nil {
			return api.TicketStopResult{}, &api.Error{Code: api.CodeInternal, Message: fmt.Sprintf("record the abandonment: %v", err)}
		}
		l.state.AbandonedAt = &at
	}
	if l.state.Phase == domain.PhaseDone || p.Abandon {
		ct := m.closeLocked(ctx, l, false)
		result.Closeout = &ct
		m.pruneImages(ctx, false)
	}
	return result, nil
}

// stopLocked is Stop for a ticket already locked and loaded.
func (m *Manager) stopLocked(ctx context.Context, l loaded, p api.TicketStopParams) (result api.TicketStopResult, err error) {
	t, st, statePath := l.ticket, l.state, l.statePath
	if p.Discard && p.KeepCheckouts {
		return api.TicketStopResult{}, invalid("discard removes the checkouts; it cannot keep them")
	}
	force := p.Force || p.Discard

	targets, unrecognized := m.stopTargets(ctx, t, st)
	if len(targets) == 0 && len(unrecognized) == 0 {
		if m.alreadyStopped(ctx, p.ID, t, st) {
			res, err := m.reg.Get(p.ID)
			if err != nil {
				return api.TicketStopResult{}, err
			}
			return api.TicketStopResult{Summary: res.Summary}, nil
		}
		if !p.Discard {
			return api.TicketStopResult{}, &api.Error{Code: api.CodeConflict, Message: fmt.Sprintf("ticket %q has nothing to stop (no checkouts)", p.ID)}
		}
		// A discard goes on: a ticket whose start failed (or never ran) may still have
		// containers or a network to remove, and its directory is archived either way.
	}
	if len(unrecognized) > 0 {
		// Not a checkout rig made: never delete it, whatever force says.
		return api.TicketStopResult{}, &api.Error{Code: api.CodeBlocked, Message: fmt.Sprintf("ticket %q has directories rig will not delete", p.ID), Details: unrecognized}
	}

	// Look before touching anything: a refused stop must leave agents and containers running.
	// A discarding stop imports nothing, so there is nothing to look at.
	if atRisk := m.inspect(ctx, targets, p.Discard); len(atRisk) > 0 && !force && !p.KeepCheckouts {
		return api.TicketStopResult{}, &api.Error{
			Code:    api.CodeBlocked,
			Message: fmt.Sprintf("ticket %q still holds work; commit it (or ask its agent to), or stop with force to discard it. Nothing was stopped", p.ID),
			Details: atRisk,
		}
	}

	removed, failures := m.teardown(ctx, p.ID, l, force)
	if len(failures) == 0 && len(m.ticketObjects(ctx, p.ID)) > 0 {
		// Something can start a container again while the ticket is torn down: sweep once
		// more, and a stop that says it succeeded must leave nothing of the ticket behind.
		if err := m.sweepContainers(ctx, p.ID); err != nil {
			failures = append(failures, err)
		}
		containersLeft := false
		for name := range m.ticketObjects(ctx, p.ID) {
			containersLeft = containersLeft || strings.HasPrefix(name, "container ")
		}
		if !containersLeft {
			if err := m.sweepNetworks(ctx, p.ID); err != nil {
				failures = append(failures, err)
			}
		}
		if left := m.ticketObjects(ctx, p.ID); len(left) > 0 {
			failures = append(failures, errors.New("the ticket's containers or networks came back while it was stopped"))
		}
	}
	m.syncTornDown(ctx, l)
	if len(failures) > 0 {
		return api.TicketStopResult{}, m.partialStop(ctx, p.ID, failures)
	}

	// The agents have stopped: import their final work, and check once more.
	if atRisk := m.inspect(ctx, targets, p.Discard); len(atRisk) > 0 && !force && !p.KeepCheckouts {
		return api.TicketStopResult{}, &api.Error{
			Code:    api.CodeBlocked,
			Message: fmt.Sprintf("ticket %q's containers are stopped, but its checkouts still hold work; resolve it, or stop with force to discard it", p.ID),
			Details: atRisk,
		}
	}

	result = api.TicketStopResult{Resources: removed}
	var checkoutFailures []string
	removedCheckout := map[string]bool{}
	for _, tg := range targets {
		info := api.StopInfo{Service: tg.svc.Name, Imported: tg.imported}
		switch {
		case p.KeepCheckouts:
		case tg.co == nil:
			info.Removed = true
		default:
			if err := tg.co.Remove(ctx, force); err != nil {
				checkoutFailures = append(checkoutFailures, fmt.Sprintf("%s: %v", tg.svc.Name, err))
				result.Services = append(result.Services, info)
				continue
			}
			info.Removed = true
		}
		if p.Discard {
			deleted, err := git.DeleteBranch(ctx, tg.svc.Repo, tg.svc.Branch)
			if err != nil {
				checkoutFailures = append(checkoutFailures, fmt.Sprintf("%s: delete branch %s: %v", tg.svc.Name, tg.svc.Branch, err))
			}
			info.BranchDeleted = deleted
		}
		removedCheckout[tg.svc.Name] = info.Removed
		result.Services = append(result.Services, info)
	}

	changed, err := m.recordStopped(statePath, targets, removedCheckout)
	if err != nil {
		return api.TicketStopResult{}, err
	}
	for _, name := range changed {
		m.publish(api.EventServiceStatus, p.ID, name, api.ServiceStatusData{Status: domain.ServiceStopped})
	}
	if len(changed) > 0 {
		m.publish(api.EventTicketStopped, p.ID, "", api.EmptyData{})
		m.note(filepath.Dir(statePath), timeline.TicketStopped, "human", "", struct{}{})
	}
	if len(checkoutFailures) > 0 {
		return api.TicketStopResult{}, &api.Error{Code: api.CodeInternal, Message: "some checkouts could not be removed", Details: checkoutFailures}
	}

	res, err := m.reg.Get(p.ID)
	if err != nil {
		return api.TicketStopResult{}, err
	}
	result.Summary = res.Summary
	return result, nil
}

// stopTargets finds each service's recorded checkout and reattaches to it. A directory
// that is not the checkout state.json says it is comes back in unrecognized.
func (m *Manager) stopTargets(ctx context.Context, t domain.Ticket, st state.State) (targets []stopTarget, unrecognized []string) {
	for _, svc := range t.Services {
		rec := st.Services[svc.Name].Checkout
		if rec.Path == "" {
			continue
		}
		if _, err := os.Stat(rec.Path); os.IsNotExist(err) {
			targets = append(targets, stopTarget{svc: svc})
			continue
		}
		co, err := git.Open(ctx, git.Spec{Repo: svc.Repo, Branch: svc.Branch, Path: rec.Path, Kind: rec.Kind})
		if err != nil {
			unrecognized = append(unrecognized, fmt.Sprintf("%s: %v", svc.Name, err))
			continue
		}
		targets = append(targets, stopTarget{svc: svc, co: co})
	}
	return targets, unrecognized
}

// inspect imports every clone's branch and lists, per service, the work that deleting
// the checkout would still lose. Discarding, it does neither: the work is meant to go.
func (m *Manager) inspect(ctx context.Context, targets []stopTarget, discard bool) (atRisk []string) {
	if discard {
		return nil
	}
	for i := range targets {
		tg := &targets[i]
		if tg.co == nil {
			continue
		}
		var importErr error
		if tg.co.Kind() == domain.CheckoutClone {
			if importErr = tg.co.Import(ctx, false); importErr == nil {
				tg.imported = true
			}
		}
		d, err := tg.co.IsDirty(ctx)
		switch {
		case err != nil:
			atRisk = append(atRisk, fmt.Sprintf("%s: cannot inspect the checkout: %v", tg.svc.Name, err))
		case d.Any():
			detail := fmt.Sprintf("%s: %s", tg.svc.Name, d.Describe())
			if importErr != nil {
				reason := strings.TrimSuffix(importErr.Error(), "; import with force to overwrite it")
				detail += fmt.Sprintf(" (the import failed: %s)", reason)
			}
			atRisk = append(atRisk, detail)
		}
	}
	return atRisk
}

// recordStopped marks every target stopped and forgets the checkouts that were
// removed. It returns the services whose status changed.
func (m *Manager) recordStopped(path string, targets []stopTarget, removed map[string]bool) ([]string, error) {
	var changed []string
	err := m.opts.States.Update(path, func(s *state.State) error {
		changed = nil
		if m.opts.Docker != nil {
			s.Network, s.EgressNetwork = state.Network{}, nil
			for name := range s.Dependencies {
				s.Dependencies[name] = state.DependencyState{Status: domain.ServiceStopped}
			}
		}
		for _, tg := range targets {
			ss := s.Services[tg.svc.Name]
			if removed[tg.svc.Name] {
				ss.Checkout = state.Checkout{}
			}
			if m.opts.Docker != nil {
				ss.ContainerID, ss.HostPort = "", 0
			}
			if ss.Status != domain.ServiceStopped {
				ss.Status = domain.ServiceStopped
				changed = append(changed, tg.svc.Name)
			}
			s.Services[tg.svc.Name] = ss
		}
		return nil
	})
	if err != nil {
		return nil, &api.Error{Code: api.CodeInternal, Message: fmt.Sprintf("record stop: %v", err)}
	}
	return changed, nil
}

// archive renames the ticket's directory to <id>.discarded-<UTC time>, with -2, -3...
// added when that name is taken, and so frees the id. A dot is not valid in a ticket
// id, so nothing reads the archive as a ticket. It returns the archive's path.
func (m *Manager) archive(id string) (string, error) {
	from := filepath.Join(m.opts.Dir, id)
	base := from + domain.DiscardedMarker + m.opts.Clock.Now().UTC().Format("20060102T150405Z")
	for n := 1; ; n++ {
		to := base
		if n > 1 {
			to = fmt.Sprintf("%s-%d", base, n)
		}
		if _, err := os.Lstat(to); err == nil {
			continue
		}
		return to, m.rename(from, to)
	}
}

// dropUnsafeServices keeps the services a discard may act on. A lenient load can hand in
// a service with no absolute repo or no branch: git would run against the daemon's own
// directory, so such a service's checkout and branch are left alone and said so.
func dropUnsafeServices(l *loaded) []domain.Service {
	var safe []domain.Service
	for _, svc := range l.ticket.Services {
		if filepath.IsAbs(svc.Repo) && svc.Branch != "" {
			safe = append(safe, svc)
			continue
		}
		l.ignored = append(l.ignored, fmt.Sprintf("service %q: its repo is not an absolute path or its branch is empty, so its checkout and branch were not removed", svc.Name))
	}
	return safe
}
