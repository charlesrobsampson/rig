package machine

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// fake is a machine whose processes are the pids in it.
type fake struct{ alive map[int]string }

func (f *fake) check(pid int, start string) bool {
	s, ok := f.alive[pid]
	return ok && s == start
}

func daemon(path string, f *fake, pid int) *Record {
	f.alive[pid] = "s1"
	return &Record{Path: path, PID: pid, Start: "s1", Alive: f.check}
}

func TestTwoDaemonsNeverExceedTheCapTogether(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slots.json")
	f := &fake{alive: map[int]string{}}
	a, b := daemon(path, f, 10), daemon(path, f, 11)
	var mu sync.Mutex
	granted := 0
	var wg sync.WaitGroup
	for i, r := range []*Record{a, b} {
		for j := 0; j < 8; j++ {
			wg.Add(1)
			go func(r *Record, name string) {
				defer wg.Done()
				if err := r.Acquire("v", name, "svc", "", 5); err == nil {
					mu.Lock()
					granted++
					mu.Unlock()
				} else if !strings.HasPrefix(err.Error(), "machine at capacity: 5 of 5") {
					t.Error(err)
				}
			}(r, string(rune('a'+i*8+j)))
		}
	}
	wg.Wait()
	if granted != 5 {
		t.Fatalf("granted %d, want 5", granted)
	}
	use, err := a.Use()
	if err != nil || len(use) != 5 {
		t.Fatalf("use %v %v", use, err)
	}
}

func TestADeadDaemonFreesItsSlots(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slots.json")
	f := &fake{alive: map[int]string{}}
	a, b := daemon(path, f, 10), daemon(path, f, 11)
	for _, n := range []string{"t1", "t2"} {
		if err := a.Acquire("v", n, "s", "", 2); err != nil {
			t.Fatal(err)
		}
	}
	err := b.Acquire("w", "t3", "s", "", 2)
	var ce *CapacityError
	if !errors.As(err, &ce) || err.Error() != "machine at capacity: 2 of 2" {
		t.Fatalf("got %v", err)
	}
	delete(f.alive, 10) // the first daemon dies
	if err := b.Acquire("w", "t3", "s", "", 2); err != nil {
		t.Fatalf("after the death: %v", err)
	}
	if use, _ := b.Use(); len(use) != 1 || use[0].Ticket != "t3" {
		t.Fatalf("use %v", use)
	}
}

func TestAReusedPidIsNotTheOwner(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slots.json")
	f := &fake{alive: map[int]string{}}
	a, b := daemon(path, f, 10), daemon(path, f, 11)
	if err := a.Acquire("v", "t1", "s", "", 1); err != nil {
		t.Fatal(err)
	}
	f.alive[10] = "other" // pid 10 is now a different process
	if err := b.Acquire("w", "t2", "s", "", 1); err != nil {
		t.Fatalf("got %v", err)
	}
}

func TestReleaseAndRepeatedAcquire(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slots.json")
	f := &fake{alive: map[int]string{}}
	a := daemon(path, f, 10)
	for i := 0; i < 3; i++ { // the same agent again is one slot
		if err := a.Acquire("v", "t1", "s", "", 1); err != nil {
			t.Fatal(err)
		}
	}
	if err := a.Acquire("v", "t2", "s", "", 1); err == nil {
		t.Fatal("second agent should be refused")
	}
	if err := a.Release("v", "t1", "s"); err != nil {
		t.Fatal(err)
	}
	if err := a.Release("v", "nothing", "s"); err != nil {
		t.Fatal(err)
	}
	if err := a.Acquire("v", "t2", "s", "", 1); err != nil {
		t.Fatal(err)
	}
}

func TestNoCapTouchesNothing(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slots.json")
	f := &fake{alive: map[int]string{}}
	a := daemon(path, f, 10)
	if err := a.Acquire("v", "t1", "s", "", 0); err != nil {
		t.Fatal(err)
	}
	if err := a.Release("v", "t1", "s"); err != nil {
		t.Fatal(err)
	}
	if use, err := a.Use(); err != nil || use != nil {
		t.Fatal(use, err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("the record was created: %v", err)
	}
}

func TestACorruptRecordIsAnErrorNamingIt(t *testing.T) {
	path := filepath.Join(t.TempDir(), "slots.json")
	os.WriteFile(path, []byte("{nope"), 0o600)
	f := &fake{alive: map[int]string{}}
	a := daemon(path, f, 10)
	err := a.Acquire("v", "t1", "s", "", 2)
	if err == nil || !strings.Contains(err.Error(), path) {
		t.Fatalf("got %v", err)
	}
}

func TestAnEndedAgentFreesItsSlotOnceLaunched(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "slots.json")
	st := filepath.Join(dir, "state.json")
	os.WriteFile(st, []byte(`{"services":{"s":{"agent":{"pane_id":"p1","state":"working"}}}}`), 0o600)
	f := &fake{alive: map[int]string{}}
	a, b := daemon(path, f, 10), daemon(path, f, 11)
	if err := a.Acquire("v", "t1", "s", st, 1); err != nil {
		t.Fatal(err)
	}
	// not launched yet: the state says nothing, so the slot stays even if it looks ended
	os.WriteFile(st, []byte(`{"services":{"s":{"agent":{"pane_id":"","state":"exited"}}}}`), 0o600)
	if err := b.Acquire("w", "t2", "s", "", 1); err == nil {
		t.Fatal("a slot not yet launched must hold")
	}
	if err := a.Confirm("v", "t1", "s"); err != nil {
		t.Fatal(err)
	}
	if err := b.Acquire("w", "t2", "s", "", 1); err != nil {
		t.Fatalf("an ended agent's slot should be free: %v", err)
	}
	// a launched agent that still runs keeps it
	os.WriteFile(st, []byte(`{"services":{"s":{"agent":{"pane_id":"p2","state":"working"}}}}`), 0o600)
	if err := a.Acquire("v", "t1", "s", st, 2); err != nil {
		t.Fatal(err)
	}
	a.Confirm("v", "t1", "s")
	if use, _ := a.Use(); len(use) != 2 {
		t.Fatalf("use %v", use)
	}
}

func TestTheRealLivenessCheck(t *testing.T) {
	if !ProcessAlive(os.Getpid(), ProcessStart(os.Getpid())) {
		t.Fatal("this process should be alive")
	}
	if ProcessAlive(0, "") || ProcessAlive(-1, "") {
		t.Fatal("pid 0 and below are not processes")
	}
	if s := ProcessStart(os.Getpid()); s != "" && ProcessAlive(os.Getpid(), s+"x") {
		t.Fatal("a different start time is a different process")
	}
}
