package lifecycle_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/lifecycle"
	"github.com/charlesrobsampson/rig/internal/reconcile"
	"github.com/charlesrobsampson/rig/internal/state"
	"github.com/charlesrobsampson/rig/internal/terminal"
	"github.com/charlesrobsampson/rig/internal/testkit"
)

const sessionUUID = "0b6f5a4e-1c2d-4e3f-8a9b-0c1d2e3f4a5b"

// lostFixture is a started ticket "demo" whose agent runs in a container, with a
// transcript of a session on disk, a fake clock and a record of what rig typed to agents.
type lostFixture struct {
	*fixture
	dk    *testkit.FakeDocker
	term  *testkit.FakeTerminal
	clock *testkit.FakeClock
	dir   string // the ticket directory

	mu    sync.Mutex
	typed []string
}

func newLostFixture(t *testing.T, mode domain.RestartAgents, withSession bool) *lostFixture {
	t.Helper()
	lf := &lostFixture{clock: testkit.NewFakeClock(epoch)}
	f, dk, term := agentsFixture(t, func(o *lifecycle.Options) {
		o.Clock = lf.clock
		o.Global.Defaults.Policy.RestartAgents = mode
		o.Deliver = func(ticket, service, text string) {
			lf.mu.Lock()
			lf.typed = append(lf.typed, ticket+"/"+service+": "+text)
			lf.mu.Unlock()
		}
	})
	lf.fixture, lf.dk, lf.term = f, dk, term
	lf.dir = f.create("demo", testkit.NewRepo(t))
	f.mustStart("demo", domain.SandboxContainer)
	if withSession {
		projects := filepath.Join(lf.dir, ".rig-claude", "svc1", "projects", "-work")
		if err := os.MkdirAll(projects, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(projects, sessionUUID+".jsonl"), []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return lf
}

// dockerRestarts does what a Docker restart did: the agent's container exits and the
// pane that was attached to it goes away.
func (lf *lostFixture) dockerRestarts() {
	lf.t.Helper()
	pane := terminal.PaneID(lf.state("demo").Services["svc1"].Agent.PaneID)
	lf.dk.Exit("rig-default-demo-coder", 137)
	lf.term.Vanish(pane)
}

func (lf *lostFixture) lost(midTurn bool) []string {
	return lf.lc.AgentsLost(ctx, "demo", []api.AgentLoss{{Service: "svc1", Reason: "the agent's container is exited", MidTurn: midTurn}})
}

func (lf *lostFixture) journal() string {
	b, _ := os.ReadFile(filepath.Join(lf.dir, "journal.jsonl"))
	return string(b)
}

func (lf *lostFixture) said() []string {
	lf.mu.Lock()
	defer lf.mu.Unlock()
	return append([]string(nil), lf.typed...)
}

func TestAutoRelaunchesALostAgentWithItsSessionAndTellsIt(t *testing.T) {
	t.Parallel()
	lf := newLostFixture(t, domain.RestartAuto, true)
	before := len(lf.term.Spawned())
	lf.dockerRestarts()

	if got := lf.lost(false); len(got) != 1 || got[0] != "svc1" {
		t.Fatalf("relaunched %v, want [svc1]", got)
	}
	spawned := lf.term.Spawned()
	if len(spawned) != before+1 {
		t.Fatalf("%d agents spawned, want one more than %d", len(spawned), before)
	}
	cmd := strings.Join(spawned[len(spawned)-1].Command, " ")
	if !strings.Contains(cmd, "--resume "+sessionUUID) {
		t.Errorf("the relaunch does not resume the session: %s", cmd)
	}
	if strings.Contains(cmd, "You are the agent for service") {
		t.Errorf("a resumed agent is not given the opening prompt again: %s", cmd)
	}
	said := lf.said()
	if len(said) != 1 || !strings.Contains(said[0], "terminal was lost") || !strings.Contains(said[0], "plan.md, tasks.md") || strings.Contains(said[0], "uncommitted") {
		t.Errorf("typed %q, want the one line without the mid-turn warning", said)
	}
	ag := lf.state("demo").Services["svc1"].Agent
	if !ag.LostAt.IsZero() || ag.PaneID == "" {
		t.Errorf("agent after relaunch = %+v, want a pane and no loss", ag)
	}
	j := lf.journal()
	for _, want := range []string{`"kind":"agent.lost"`, `"action":"relaunched"`, `"kind":"agent.restarted"`} {
		if !strings.Contains(j, want) {
			t.Errorf("journal lacks %s:\n%s", want, j)
		}
	}
}

func TestAMidTurnAgentIsToldToCheckGitStatusFirst(t *testing.T) {
	t.Parallel()
	lf := newLostFixture(t, domain.RestartAuto, true)
	lf.dockerRestarts()
	lf.lost(true)
	said := lf.said()
	if len(said) != 1 || !strings.Contains(said[0], "git status") || !strings.Contains(said[0], "uncommitted") {
		t.Errorf("typed %q, want the mid-turn warning", said)
	}
}

func TestWithoutASessionTheAgentStartsFreshAndIsStillTold(t *testing.T) {
	t.Parallel()
	lf := newLostFixture(t, domain.RestartAuto, false)
	lf.dockerRestarts()
	lf.lost(false)
	spawned := lf.term.Spawned()
	cmd := strings.Join(spawned[len(spawned)-1].Command, " ")
	if strings.Contains(cmd, "--resume") || !strings.Contains(cmd, "You are the agent for service") {
		t.Errorf("command = %s, want a fresh launch with the opening prompt", cmd)
	}
	if len(lf.said()) != 1 || !strings.Contains(lf.journal(), "fresh") {
		t.Errorf("typed %q, journal %s", lf.said(), lf.journal())
	}
}

func TestAskRecordsTheLossAndRelaunchesNothingUntilToldTo(t *testing.T) {
	t.Parallel()
	lf := newLostFixture(t, domain.RestartAsk, true)
	before := len(lf.term.Spawned())
	lf.dockerRestarts()

	if got := lf.lost(false); len(got) != 0 {
		t.Fatalf("relaunched %v under ask", got)
	}
	if len(lf.term.Spawned()) != before || len(lf.said()) != 0 {
		t.Fatalf("an agent was started or told under ask")
	}
	if ag := lf.state("demo").Services["svc1"].Agent; ag.LostAt.IsZero() {
		t.Fatalf("the loss is not recorded: %+v", ag)
	}
	if !strings.Contains(lf.journal(), `"kind":"agent.lost"`) || !strings.Contains(lf.journal(), "asked") {
		t.Errorf("journal = %s", lf.journal())
	}

	res, err := lf.lc.RestartAgents(ctx, api.AgentRestartParams{Ticket: "demo"})
	if err != nil || len(res.Agents) != 1 || res.Agents[0].Error != "" || !res.Agents[0].Resumed {
		t.Fatalf("restart = %+v, %v", res, err)
	}
	if len(lf.term.Spawned()) != before+1 || len(lf.said()) != 1 {
		t.Errorf("the command did not relaunch and tell the agent")
	}
	if !lf.state("demo").Services["svc1"].Agent.LostAt.IsZero() {
		t.Errorf("still lost after the relaunch")
	}
}

func TestOffOnlyRecordsAndTheCommandStillWorks(t *testing.T) {
	t.Parallel()
	lf := newLostFixture(t, domain.RestartOff, true)
	before := len(lf.term.Spawned())
	lf.dockerRestarts()
	if got := lf.lost(false); len(got) != 0 || len(lf.term.Spawned()) != before {
		t.Fatalf("off relaunched %v", got)
	}
	if !strings.Contains(lf.journal(), `"kind":"agent.lost"`) || !strings.Contains(lf.journal(), "none") {
		t.Errorf("journal = %s", lf.journal())
	}
	if res, err := lf.lc.RestartAgents(ctx, api.AgentRestartParams{All: true}); err != nil || len(res.Agents) != 1 {
		t.Errorf("restart --all = %+v, %v", res, err)
	}
}

func TestAStoppedTicketIsNeverRelaunched(t *testing.T) {
	t.Parallel()
	lf := newLostFixture(t, domain.RestartAuto, true)
	lf.mustStop("demo", false, false)
	before := len(lf.term.Spawned())
	if got := lf.lost(false); len(got) != 0 || len(lf.term.Spawned()) != before {
		t.Fatalf("a stopped ticket's agent was relaunched: %v", got)
	}
	if strings.Contains(lf.journal(), "agent.lost") {
		t.Errorf("a stop is not a loss, but the journal says one: %s", lf.journal())
	}
	if _, err := lf.lc.RestartAgents(ctx, api.AgentRestartParams{Ticket: "demo"}); err == nil {
		t.Errorf("restart-agents on a stopped ticket succeeded")
	}
	if len(lf.term.Spawned()) != before {
		t.Errorf("an agent was started for a stopped ticket")
	}
}

func TestADoneTicketIsNeverRelaunched(t *testing.T) {
	t.Parallel()
	lf := newLostFixture(t, domain.RestartAuto, true)
	lf.dockerRestarts()
	err := lf.states.Update(filepath.Join(lf.dir, "state.json"), func(s *state.State) error {
		s.Phase = domain.PhaseDone
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	before := len(lf.term.Spawned())
	if got := lf.lost(false); len(got) != 0 || len(lf.term.Spawned()) != before {
		t.Fatalf("a done ticket's agent was relaunched: %v", got)
	}
	if res, err := lf.lc.RestartAgents(ctx, api.AgentRestartParams{All: true}); err != nil || len(res.Agents) != 0 {
		t.Errorf("restart --all = %+v, %v; want nothing for a done ticket", res, err)
	}
}

func TestASecondLossWithinAMinuteIsNotRelaunchedInALoop(t *testing.T) {
	t.Parallel()
	lf := newLostFixture(t, domain.RestartAuto, true)
	lf.dockerRestarts()
	if got := lf.lost(false); len(got) != 1 {
		t.Fatalf("first loss: relaunched %v", got)
	}
	spawns := len(lf.term.Spawned())

	lf.dockerRestarts() // lost again at once
	lf.clock.Advance(30 * time.Second)
	if got := lf.lost(false); len(got) != 0 || len(lf.term.Spawned()) != spawns {
		t.Fatalf("second loss within a minute: relaunched %v", got)
	}
	if ag := lf.state("demo").Services["svc1"].Agent; ag.LostAt.IsZero() {
		t.Errorf("the second loss must stay recorded for a person: %+v", ag)
	}

	// a person can still do it by hand, and later losses are relaunched again
	if res, err := lf.lc.RestartAgents(ctx, api.AgentRestartParams{Ticket: "demo"}); err != nil || len(res.Agents) != 1 || res.Agents[0].Error != "" {
		t.Fatalf("by hand: %+v, %v", res, err)
	}
	lf.dockerRestarts()
	lf.clock.Advance(2 * time.Minute)
	if got := lf.lost(false); len(got) != 1 {
		t.Errorf("a loss after the guard is relaunched: got %v", got)
	}
}

func TestAStopBetweenTheDecisionAndTheLaunchWins(t *testing.T) {
	t.Parallel()
	lf := newLostFixture(t, domain.RestartAsk, true)
	lf.dockerRestarts()
	lf.lost(false) // recorded, waiting; a relaunch is decided now ...
	lf.mustStop("demo", false, false)
	before := len(lf.term.Spawned())
	// ... but the stop got in before its launch took the ticket's lock
	if err := lf.lc.StartOnly(ctx, "demo", map[string]string{"svc1": sessionUUID}); err != nil {
		t.Fatal(err)
	}
	if len(lf.term.Spawned()) != before || lf.state("demo").Services["svc1"].Status != domain.ServiceStopped {
		t.Errorf("a stopped ticket was started again: %d spawns, status %s", len(lf.term.Spawned()), lf.state("demo").Services["svc1"].Status)
	}
}

func TestDetectionAndRelaunchWorkTogetherThroughTheReconciler(t *testing.T) {
	t.Parallel()
	lf := newLostFixture(t, domain.RestartAuto, true)
	rec := reconcile.New(reconcile.Options{Dir: lf.fixture.dir, States: lf.states, Docker: lf.dk, Backend: lf.term, Clock: lf.clock, Busy: lf.lc.Busy, OnLost: lf.lc.AgentsLost})
	lf.states.Update(filepath.Join(lf.dir, "state.json"), func(s *state.State) error {
		ss := s.Services["svc1"]
		ss.Agent.State = domain.AgentWorking
		s.Services["svc1"] = ss
		return nil
	})
	before := len(lf.term.Spawned())
	lf.dockerRestarts()

	res, err := rec.Reconcile(ctx, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(lf.term.Spawned()) != before+1 {
		t.Fatalf("%d spawns, want %d: the lost agent was not relaunched", len(lf.term.Spawned()), before+1)
	}
	said := lf.said()
	if len(said) != 1 || !strings.Contains(said[0], "uncommitted") {
		t.Errorf("typed %q, want the one line with the mid-turn warning", said)
	}
	for _, d := range res.Drift {
		if strings.HasPrefix(d.Kind, "agent_") {
			t.Errorf("drift %s remains after the relaunch: %s", d.Kind, d.Detail)
		}
	}
	// a later pass finds nothing wrong
	if again, _ := rec.Reconcile(ctx, false); len(again.Drift) != 0 || len(lf.term.Spawned()) != before+1 {
		t.Errorf("second pass: drift %v, spawns %d", again.Drift, len(lf.term.Spawned()))
	}
}
