package reconcile_test

import (
	"context"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/reconcile"
	"github.com/charlesrobsampson/rig/internal/state"
)

// lostWatcher is an OnLost that records what it is told and relaunches what it is told to.
type lostWatcher struct {
	calls    [][]api.AgentLoss
	relaunch map[string]bool
}

func (w *lostWatcher) onLost(_ context.Context, ticket string, losses []api.AgentLoss) []string {
	w.calls = append(w.calls, losses)
	var done []string
	for _, l := range losses {
		if w.relaunch[l.Service] {
			done = append(done, l.Service)
		}
	}
	return done
}

func (f *fixture) watching(w *lostWatcher) {
	f.r = reconcile.New(reconcile.Options{
		Dir: f.dir, States: f.states, Docker: f.dk, Backend: f.term, Bus: f.bus, Clock: f.clock,
		Busy: func(id string) bool { return f.busy[id] }, Interval: time.Minute, OnLost: w.onLost,
	})
}

func has(res api.ReconcileResult, kind string) bool {
	for _, d := range res.Drift {
		if d.Kind == kind {
			return true
		}
	}
	return false
}

func TestALostAgentContainerIsReportedToTheOwnerOnce(t *testing.T) {
	f := newFixture(t)
	w := &lostWatcher{}
	f.watching(w)
	r := f.runningTicket("demo")
	f.dk.StopContainer(ctx, r.agent.ID, time.Second) // Docker restarted
	f.term.Vanish(r.pane)

	res := f.run(false)
	if len(w.calls) != 1 || len(w.calls[0]) != 1 || w.calls[0][0].Service != "api" || !strings.Contains(w.calls[0][0].Reason, "container") || !w.calls[0][0].MidTurn {
		t.Fatalf("OnLost calls = %+v, want one loss of api, mid-turn", w.calls)
	}
	var item *api.DriftItem
	for i, d := range res.Drift {
		if d.Kind == reconcile.AgentLost {
			item = &res.Drift[i]
		}
	}
	if item == nil || !strings.Contains(item.Detail, "rig restart-agents demo") {
		t.Fatalf("drift = %s; want one agent_lost item naming the command", kinds(res))
	}
	if !has(res, reconcile.AgentContainerMissing) {
		t.Errorf("the container drift item is gone while the agent is not relaunched: %s", kinds(res))
	}

	// the owner has recorded the loss in state.json: a second pass tells it nothing new
	f.states.Update(filepath.Join(f.dir, "demo", "state.json"), func(s *state.State) error {
		ss := s.Services["api"]
		ss.Agent.LostAt = epoch
		s.Services["api"] = ss
		return nil
	})
	res = f.run(false)
	if len(w.calls) != 1 || !has(res, reconcile.AgentLost) {
		t.Errorf("second pass: %d calls, drift %s; want no new call and the item kept", len(w.calls), kinds(res))
	}
}

func TestARelaunchedAgentsDriftItemsClose(t *testing.T) {
	f := newFixture(t)
	w := &lostWatcher{relaunch: map[string]bool{"api": true}}
	f.watching(w)
	r := f.runningTicket("demo")
	f.dk.StopContainer(ctx, r.agent.ID, time.Second)
	f.term.Vanish(r.pane)

	res := f.run(false)
	for _, kind := range []string{reconcile.AgentLost, reconcile.AgentContainerMissing, reconcile.AgentPaneMissing} {
		if has(res, kind) {
			t.Errorf("%s is still drift after the relaunch: %s", kind, kinds(res))
		}
	}
}

func TestAStoppedOrDoneTicketsAgentIsNotLost(t *testing.T) {
	f := newFixture(t)
	w := &lostWatcher{}
	f.watching(w)
	r := f.runningTicket("stopped")
	f.dk.StopContainer(ctx, r.agent.ID, time.Second)
	f.states.Update(filepath.Join(f.dir, "stopped", "state.json"), func(s *state.State) error {
		ss := s.Services["api"] // what a stop leaves: no pane, status stopped
		ss.Agent.PaneID, ss.Status = "", domain.ServiceStopped
		s.Services["api"] = ss
		return nil
	})
	d := f.runningTicket("finished")
	f.dk.StopContainer(ctx, d.agent.ID, time.Second)
	f.states.Update(filepath.Join(f.dir, "finished", "state.json"), func(s *state.State) error {
		s.Phase = domain.PhaseDone
		return nil
	})

	res := f.run(false)
	if len(w.calls) != 0 || has(res, reconcile.AgentLost) {
		t.Errorf("calls %v, drift %s; a stopped or done ticket has no lost agent", w.calls, kinds(res))
	}
}

func TestAPaneThatEndedWithItsContainerRunningIsAPersonQuitting(t *testing.T) {
	f := newFixture(t)
	w := &lostWatcher{}
	f.watching(w)
	r := f.runningTicket("demo")
	f.term.Exit(r.pane, 0)
	f.run(false)
	if len(w.calls) != 0 {
		t.Errorf("calls = %+v, want none: the container is running", w.calls)
	}
}

func TestAHostAgentWhoseTerminalPaneWentAwayIsLost(t *testing.T) {
	f := newFixture(t)
	w := &lostWatcher{}
	f.watching(w)
	r := f.runningTicket("demo")
	f.states.Update(filepath.Join(f.dir, "demo", "state.json"), func(s *state.State) error {
		ss := s.Services["api"]
		ss.Agent.ContainerID = "" // an agent on the host
		s.Services["api"] = ss
		return nil
	})
	f.term.Vanish(r.pane)
	f.run(false)
	if len(w.calls) != 1 || !strings.Contains(w.calls[0][0].Reason, "pane") {
		t.Errorf("calls = %+v, want one loss because of the pane", w.calls)
	}
}

func TestAHostAgentThatReportedItsOwnExitIsNotLost(t *testing.T) {
	f := newFixture(t)
	w := &lostWatcher{}
	f.watching(w)
	r := f.runningTicket("demo")
	f.states.Update(filepath.Join(f.dir, "demo", "state.json"), func(s *state.State) error {
		ss := s.Services["api"]
		ss.Agent.ContainerID, ss.Agent.State, ss.Agent.EndedByHook = "", domain.AgentExited, true // /exit, then the pane was dropped
		s.Services["api"] = ss
		return nil
	})
	f.term.Vanish(r.pane)
	res := f.run(false)
	if len(w.calls) != 0 || has(res, reconcile.AgentLost) {
		t.Errorf("calls %v, drift %s; a person's /exit is not a loss", w.calls, kinds(res))
	}
}
