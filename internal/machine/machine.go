// Package machine keeps the record of the agents running on this machine, shared by
// every daemon on it, so that a cap on agents holds across vessels (docs/formats.md
// "The machine's cap").
//
// The record is a JSON file. Every operation takes an exclusive lock on a sibling lock
// file, drops the entries whose owner process is gone, acts, and writes the file back
// atomically. A daemon that dies therefore frees its slots the next time anything looks.
package machine

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

// Slot is one agent holding one place under the cap.
type Slot struct {
	// Owner is the daemon that holds it: its pid and the process's start time, which
	// tells a reused pid from the daemon that died.
	OwnerPID   int    `json:"owner_pid"`
	OwnerStart string `json:"owner_start,omitempty"`
	Vessel     string `json:"vessel"`
	Ticket     string `json:"ticket"`
	Service    string `json:"service"`
	// State is the ticket's state.json, which says whether the agent still runs. Spawned
	// is set once the agent is launched and recorded there: until then the state says
	// nothing about it, so only its owner's death frees the slot.
	State   string `json:"state,omitempty"`
	Spawned bool   `json:"spawned,omitempty"`
	At      string `json:"at"`
}

func (s Slot) key() string { return s.Vessel + "\x00" + s.Ticket + "\x00" + s.Service }

type file struct {
	Slots []Slot `json:"slots"`
}

// Record is a handle on the shared record, for one daemon (one owner).
type Record struct {
	Path string
	// Owner is this process; the zero value is filled in by New.
	PID   int
	Start string
	// Alive says whether the process with this pid and start time still runs; nil means
	// the real check.
	Alive func(pid int, start string) bool
	// Gone says whether a launched agent's slot is free because the agent has ended;
	// nil means AgentGone.
	Gone func(Slot) bool
	// Now is the clock for Slot.At; nil means time.Now.
	Now func() time.Time
}

// New returns a record handle owned by this process.
func New(path string) *Record {
	pid := os.Getpid()
	return &Record{Path: path, PID: pid, Start: ProcessStart(pid)}
}

// CapacityError is the refusal of an Acquire when no slot is free.
type CapacityError struct{ InUse, Cap int }

func (e *CapacityError) Error() string {
	return fmt.Sprintf("machine at capacity: %d of %d", e.InUse, e.Cap)
}

func (r *Record) alive(pid int, start string) bool {
	if r.Alive != nil {
		return r.Alive(pid, start)
	}
	return ProcessAlive(pid, start)
}

func (r *Record) gone(s Slot) bool {
	if !s.Spawned {
		return false
	}
	if r.Gone != nil {
		return r.Gone(s)
	}
	return AgentGone(s)
}

// AgentGone reads the slot's state.json: the agent has ended when its service has no
// pane or the supervisor recorded it as exited, and when the file is gone. A file that
// cannot be read or parsed is not evidence of an end.
func AgentGone(s Slot) bool {
	data, err := os.ReadFile(s.State)
	if errors.Is(err, fs.ErrNotExist) {
		return true
	}
	if err != nil {
		return false
	}
	var st struct {
		Services map[string]struct {
			Agent struct {
				PaneID string `json:"pane_id"`
				State  string `json:"state"`
			} `json:"agent"`
		} `json:"services"`
	}
	if json.Unmarshal(data, &st) != nil {
		return false
	}
	a := st.Services[s.Service].Agent
	return a.PaneID == "" || a.State == "exited"
}

// locked runs fn with the record's lock held and the live slots loaded. fn returns the
// slots to keep and whether to write them; pruned entries are written back whenever
// write is true.
func (r *Record) locked(fn func(live []Slot) (keep []Slot, write bool, err error)) error {
	if err := os.MkdirAll(filepath.Dir(r.Path), 0o755); err != nil {
		return err
	}
	lock, err := os.OpenFile(r.Path+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return fmt.Errorf("lock %s: %w", r.Path, err)
	}
	defer syscall.Flock(int(lock.Fd()), syscall.LOCK_UN)

	all, err := r.read()
	if err != nil {
		return err
	}
	var live []Slot
	for _, s := range all {
		if r.alive(s.OwnerPID, s.OwnerStart) && !r.gone(s) {
			live = append(live, s)
		}
	}
	keep, write, err := fn(live)
	if err != nil {
		return err
	}
	if !write && len(live) == len(all) {
		return nil
	}
	if !write {
		keep = live
	}
	return r.write(keep)
}

// read loads the file; a missing file is empty, a corrupt one is an error naming it
// (resetting it would let the cap be exceeded without anyone knowing).
func (r *Record) read() ([]Slot, error) {
	data, err := os.ReadFile(r.Path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var f file
	if err := json.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("the machine's agent record %s is not valid JSON (%v); fix or remove it", r.Path, err)
	}
	return f.Slots, nil
}

func (r *Record) write(slots []Slot) error {
	data, err := json.MarshalIndent(file{Slots: slots}, "", "  ")
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(r.Path), ".machine-slots-*")
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.Write(append(data, '\n')); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmp.Name(), r.Path)
}

// Acquire takes a slot for an agent unless limit slots are already held by live
// owners, when it returns a *CapacityError. A slot this owner already holds for the
// same agent is kept and always passes: an agent already running is never refused.
// limit <= 0 means no cap and records nothing.
func (r *Record) Acquire(vessel, ticket, service, statePath string, limit int) error {
	if limit <= 0 {
		return nil
	}
	want := Slot{OwnerPID: r.PID, OwnerStart: r.Start, Vessel: vessel, Ticket: ticket, Service: service, State: statePath}
	return r.locked(func(live []Slot) ([]Slot, bool, error) {
		for i, s := range live {
			if s.key() == want.key() {
				// a launch again of the same agent keeps its slot (it is never refused);
				// a daemon other than the one that held it takes it over. Either way the
				// state no longer tells whether this launch has happened.
				live[i].OwnerPID, live[i].OwnerStart, live[i].State, live[i].Spawned = r.PID, r.Start, statePath, false
				return live, true, nil
			}
		}
		if len(live) >= limit {
			return nil, false, &CapacityError{InUse: len(live), Cap: limit}
		}
		now := time.Now
		if r.Now != nil {
			now = r.Now
		}
		want.At = now().UTC().Format(time.RFC3339)
		return append(live, want), true, nil
	})
}

// Adopt records an agent that is already running, whatever the cap says: refusing it
// would not stop it. It is recorded as launched. Not for a new launch (see Acquire).
func (r *Record) Adopt(vessel, ticket, service, statePath string) error {
	want := Slot{OwnerPID: r.PID, OwnerStart: r.Start, Vessel: vessel, Ticket: ticket, Service: service, State: statePath, Spawned: true}
	return r.locked(func(live []Slot) ([]Slot, bool, error) {
		for i, s := range live {
			if s.key() == want.key() {
				live[i].OwnerPID, live[i].OwnerStart, live[i].State = r.PID, r.Start, statePath
				return live, true, nil
			}
		}
		now := time.Now
		if r.Now != nil {
			now = r.Now
		}
		want.At = now().UTC().Format(time.RFC3339)
		return append(live, want), true, nil
	})
}

// Confirm marks the agent's slot as launched and recorded in its state, from when the
// state can free it. A slot that is not there is fine.
func (r *Record) Confirm(vessel, ticket, service string) error {
	if _, err := os.Stat(r.Path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	k := Slot{Vessel: vessel, Ticket: ticket, Service: service}.key()
	return r.locked(func(live []Slot) ([]Slot, bool, error) {
		for i := range live {
			if live[i].key() == k && live[i].OwnerPID == r.PID {
				live[i].Spawned = true
			}
		}
		return live, true, nil
	})
}

// Release frees the agent's slot; a slot that is not there is fine.
func (r *Record) Release(vessel, ticket, service string) error {
	if _, err := os.Stat(r.Path); errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	k := Slot{Vessel: vessel, Ticket: ticket, Service: service}.key()
	return r.locked(func(live []Slot) ([]Slot, bool, error) {
		var keep []Slot
		for _, s := range live {
			if s.key() != k {
				keep = append(keep, s)
			}
		}
		return keep, len(keep) != len(live), nil
	})
}

// Use returns the slots held by live owners, oldest first. It writes nothing when the
// record does not exist.
func (r *Record) Use() ([]Slot, error) {
	if _, err := os.Stat(r.Path); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	var out []Slot
	err := r.locked(func(live []Slot) ([]Slot, bool, error) {
		out = append([]Slot(nil), live...)
		return live, false, nil
	})
	sort.SliceStable(out, func(i, j int) bool { return out[i].At < out[j].At })
	return out, err
}

// ProcessAlive says whether pid runs and, when start is known, is the same process.
func ProcessAlive(pid int, start string) bool {
	if pid <= 0 {
		return false
	}
	if err := syscall.Kill(pid, 0); err != nil && !errors.Is(err, syscall.EPERM) {
		return false
	}
	if start == "" {
		return true
	}
	now := ProcessStart(pid)
	return now == "" || now == start
}

// ProcessStart is an identifier of when the process started (field 22 of
// /proc/<pid>/stat), or "" where the system does not say.
func ProcessStart(pid int) string {
	data, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return ""
	}
	// the command name is in parentheses and may hold spaces: count from the last ")"
	s := string(data)
	i := strings.LastIndex(s, ")")
	if i < 0 {
		return ""
	}
	fields := strings.Fields(s[i+1:])
	if len(fields) < 20 {
		return ""
	}
	return fields[19]
}
