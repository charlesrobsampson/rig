package lifecycle_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/config"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/lifecycle"
	"github.com/charlesrobsampson/rig/internal/machine"
	"github.com/charlesrobsampson/rig/internal/state"
	"github.com/charlesrobsampson/rig/internal/testkit"
)

// fakeMachine is the processes of a machine: the pids in it are alive.
type fakeMachine struct{ alive map[int]bool }

func (fm *fakeMachine) record(path string, pid int) *machine.Record {
	fm.alive[pid] = true
	return &machine.Record{Path: path, PID: pid, Start: "s", Alive: func(p int, _ string) bool { return fm.alive[p] }}
}

// vesselOnMachine is a fixture whose daemon shares the machine's record at path.
func vesselOnMachine(t *testing.T, name string, rec *machine.Record, max int, spend func() (float64, error), monthCap float64) (*fixture, *testkit.FakeTerminal) {
	return agentFixture(t, func(o *lifecycle.Options) {
		o.Vessel, o.Machine, o.MachineSpend = name, rec, spend
		o.Global.Machine = config.Machine{MaxAgents: max, MaxMonthUSD: monthCap}
	})
}

func launched(res api.TicketStartResult) (n int, refused []string) {
	for _, a := range res.Agents {
		if a.Launched {
			n++
		}
		if a.Error != "" {
			refused = append(refused, a.Error)
		}
	}
	return
}

func TestTwoDaemonsOnOneMachineNeverExceedTheAgentCapTogether(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "slots.json")
	fm := &fakeMachine{alive: map[int]bool{}}
	a, termA := vesselOnMachine(t, "north", fm.record(path, 10), 3, nil, 0)
	b, termB := vesselOnMachine(t, "south", fm.record(path, 11), 3, nil, 0)
	a.create("a1", testkit.NewRepo(t), testkit.NewRepo(t))
	b.create("b1", testkit.NewRepo(t), testkit.NewRepo(t))

	na, refA := launched(a.mustStart("a1", domain.SandboxHost))
	nb, refB := launched(b.mustStart("b1", domain.SandboxHost))
	if na != 2 || len(refA) != 0 {
		t.Fatalf("first vessel: %d launched, refused %v", na, refA)
	}
	if nb != 1 || len(refB) != 1 || refB[0] != "machine at capacity: 3 of 3" {
		t.Fatalf("second vessel: %d launched, refused %v", nb, refB)
	}
	if len(termA.Spawned())+len(termB.Spawned()) != 3 {
		t.Fatalf("spawned %d, want 3", len(termA.Spawned())+len(termB.Spawned()))
	}

	// stopping an agent frees its slot: the refused one starts on the next start
	if _, err := a.stop("a1", false, false); err != nil {
		t.Fatal(err)
	}
	n, ref := launched(b.mustStart("b1", domain.SandboxHost))
	if n != 1 || len(ref) != 0 {
		t.Fatalf("after the stop: %d launched, refused %v", n, ref)
	}
}

func TestADaemonThatDiesFreesItsAgentSlots(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "slots.json")
	fm := &fakeMachine{alive: map[int]bool{}}
	a, _ := vesselOnMachine(t, "north", fm.record(path, 10), 2, nil, 0)
	b, _ := vesselOnMachine(t, "south", fm.record(path, 11), 2, nil, 0)
	a.create("a1", testkit.NewRepo(t), testkit.NewRepo(t))
	b.create("b1", testkit.NewRepo(t))
	a.mustStart("a1", domain.SandboxHost)
	if n, ref := launched(b.mustStart("b1", domain.SandboxHost)); n != 0 || len(ref) != 1 {
		t.Fatalf("want refused: %d %v", n, ref)
	}
	fm.alive[10] = false
	if n, ref := launched(b.mustStart("b1", domain.SandboxHost)); n != 1 || len(ref) != 0 {
		t.Fatalf("after the death: %d %v", n, ref)
	}
}

func TestAnAgentThatEndedFreesItsSlot(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "slots.json")
	fm := &fakeMachine{alive: map[int]bool{}}
	a, _ := vesselOnMachine(t, "north", fm.record(path, 10), 1, nil, 0)
	b, _ := vesselOnMachine(t, "south", fm.record(path, 11), 1, nil, 0)
	a.create("a1", testkit.NewRepo(t))
	b.create("b1", testkit.NewRepo(t))
	a.mustStart("a1", domain.SandboxHost)
	// the supervisor records an ended agent in state.json
	st := filepath.Join(a.dir, "a1", "state.json")
	if err := a.states.Update(st, func(s *state.State) error {
		ss := s.Services["svc1"]
		ss.Agent.State = domain.AgentExited
		s.Services["svc1"] = ss
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if n, ref := launched(b.mustStart("b1", domain.SandboxHost)); n != 1 || len(ref) != 0 {
		t.Fatalf("%d %v", n, ref)
	}
}

func TestAMonthlySpendAtTheCapRefusesALaunch(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "slots.json")
	fm := &fakeMachine{alive: map[int]bool{}}
	spent := 49.0
	a, term := vesselOnMachine(t, "north", fm.record(path, 10), 5, func() (float64, error) { return spent, nil }, 50)
	a.create("a1", testkit.NewRepo(t))
	spent = 50
	n, ref := launched(a.mustStart("a1", domain.SandboxHost))
	if n != 0 || len(ref) != 1 || ref[0] != "machine spend this month $50.00 has reached the cap $50.00 (machine.max_month_usd)" || len(term.Spawned()) != 0 {
		t.Fatalf("%d %v", n, ref)
	}
	spent = 49
	if n, ref := launched(a.mustStart("a1", domain.SandboxHost)); n != 1 || len(ref) != 0 {
		t.Fatalf("%d %v", n, ref)
	}
}

func TestWithNoMachineSettingNothingIsRecorded(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "slots.json")
	fm := &fakeMachine{alive: map[int]bool{}}
	a, _ := vesselOnMachine(t, "north", fm.record(path, 10), 0, nil, 0)
	a.create("a1", testkit.NewRepo(t), testkit.NewRepo(t), testkit.NewRepo(t))
	if n, ref := launched(a.mustStart("a1", domain.SandboxHost)); n != 3 || len(ref) != 0 {
		t.Fatalf("%d %v", n, ref)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the record was written: %v", err)
	}
}

func TestADaemonRestartKeepsRunningAgentsEvenAtTheCap(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "slots.json")
	fm := &fakeMachine{alive: map[int]bool{}}
	a, _ := vesselOnMachine(t, "north", fm.record(path, 10), 1, nil, 0)
	a.create("a1", testkit.NewRepo(t))
	a.mustStart("a1", domain.SandboxHost)
	os.Remove(path) // the record was lost; the agent still runs
	res := a.mustStart("a1", domain.SandboxHost)
	if _, ref := launched(res); len(ref) != 0 || agentByService(res)["svc1"].Note != "already running" {
		t.Fatalf("%+v", res.Agents)
	}
	use, _ := fm.record(path, 10).Use()
	if len(use) != 1 {
		t.Fatalf("use %v", use)
	}
}

func capOf(path string, max int) func(*lifecycle.Options) {
	fm := &fakeMachine{alive: map[int]bool{}}
	return func(o *lifecycle.Options) {
		o.Vessel, o.Machine = "north", fm.record(path, 10)
		o.Global.Machine = config.Machine{MaxAgents: max}
	}
}

func TestAReviewerTakesASlotUnderTheMachinesCap(t *testing.T) {
	t.Parallel()
	// the coder holds the one slot: the reviewer is refused, naming the cap
	r := newReviewRigWith(t, "{}", capOf(filepath.Join(t.TempDir(), "slots.json"), 1))
	r.commit("a.txt", "first\n")
	r.record("svc1", "review.ready", "done", nil)
	if rv := r.review(); rv.Status != domain.ReviewStopped || !strings.Contains(rv.Reason, "machine at capacity: 1 of 1") {
		t.Fatalf("review = %+v", rv)
	}
	if r.reviewerSpawns() != 0 {
		t.Fatal("a reviewer was spawned over the cap")
	}

	// with room for both, the reviewer runs and holds a second slot
	path := filepath.Join(t.TempDir(), "slots.json")
	r = newReviewRigWith(t, "{}", capOf(path, 2))
	r.commit("a.txt", "first\n")
	if err := r.record("svc1", "review.ready", "done", nil); err != nil {
		t.Fatal(err)
	}
	fm := &fakeMachine{alive: map[int]bool{}}
	if use, _ := fm.record(path, 10).Use(); len(use) != 2 {
		t.Fatalf("use %v", use)
	}
}

func TestADaemonStartCountsTheAgentsWhosePanesSurvived(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "slots.json")
	fm := &fakeMachine{alive: map[int]bool{}}
	a, term := vesselOnMachine(t, "north", fm.record(path, 10), 3, nil, 0)
	a.create("a1", testkit.NewRepo(t), testkit.NewRepo(t), testkit.NewRepo(t))
	a.mustStart("a1", domain.SandboxHost)

	fm.alive[10] = false // the daemon died; its panes did not
	rec := fm.record(path, 20)
	restarted := lifecycle.New(lifecycle.Options{
		Dir: a.dir, States: a.states, Bus: a.bus, Vessel: "north", Machine: rec, Backend: term, BackendName: "fake",
		Global: config.Global{Defaults: config.Defaults{BranchPrefix: "rig/"}, Machine: config.Machine{MaxAgents: 3}},
	})
	if n, err := restarted.AdoptRunningAgents(ctx); err != nil || n != 3 {
		t.Fatalf("adopted %d, %v", n, err)
	}
	b, _ := vesselOnMachine(t, "south", fm.record(path, 11), 3, nil, 0)
	b.create("b1", testkit.NewRepo(t))
	if n, ref := launched(b.mustStart("b1", domain.SandboxHost)); n != 0 || len(ref) != 1 {
		t.Fatalf("another vessel launched over the cap: %d %v", n, ref)
	}
}

func TestAFailingRecordIsReportedNotSilent(t *testing.T) {
	t.Parallel()
	path := filepath.Join(t.TempDir(), "slots.json")
	fm := &fakeMachine{alive: map[int]bool{}}
	var warned []string
	a, _ := agentFixture(t, func(o *lifecycle.Options) {
		o.Vessel, o.Machine = "north", fm.record(path, 10)
		o.Global.Machine = config.Machine{MaxAgents: 2}
		o.Warn = func(msg string, args ...any) { warned = append(warned, msg) }
	})
	a.create("a1", testkit.NewRepo(t))
	a.mustStart("a1", domain.SandboxHost)
	os.WriteFile(path, []byte("{broken"), 0o600)
	res := a.mustStart("a1", domain.SandboxHost) // already running: adopted
	if len(res.Warnings) == 0 || !strings.Contains(strings.Join(res.Warnings, "\n"), "slots.json") {
		t.Fatalf("warnings %v", res.Warnings)
	}
	if len(warned) == 0 {
		t.Fatal("nothing was logged")
	}
}
