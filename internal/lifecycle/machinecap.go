package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/terminal"
	"os"
	"path/filepath"

	"github.com/charlesrobsampson/rig/internal/machine"
)

// machineRecord is the shared record of the agents on this machine, or nil when the
// machine sets no cap on agents (nothing is then read or written).
func (m *Manager) machineRecord() *machine.Record {
	if m.opts.Global.Machine.MaxAgents <= 0 {
		return nil
	}
	if m.opts.Machine != nil {
		return m.opts.Machine
	}
	m.machineOnce.Do(func() {
		if p := m.opts.Global.Machine.Record; p != "" {
			m.machine = machine.New(p)
		}
	})
	return m.machine
}

func (m *Manager) vesselName() string {
	if m.opts.Vessel == "" {
		return "default"
	}
	return m.opts.Vessel
}

// takeMachineSlot lets an agent's launch through the machine's caps (machine.max_agents,
// machine.max_month_usd) or refuses it with the reason. The vessel's own limit is not
// here: it is checked when the ticket starts, so it applies inside the machine's.
func (m *Manager) takeMachineSlot(ticket, service, statePath string) error {
	if limit := m.opts.Global.Machine.MaxMonthUSD; limit > 0 && m.opts.MachineSpend != nil {
		spent, err := m.opts.MachineSpend()
		if err != nil {
			return fmt.Errorf("check the machine's spend this month: %w", err)
		}
		if spent >= limit {
			return fmt.Errorf("machine spend this month $%.2f has reached the cap $%.2f (machine.max_month_usd)", spent, limit)
		}
	}
	rec := m.machineRecord()
	if rec == nil {
		return nil
	}
	err := rec.Acquire(m.vesselName(), ticket, service, statePath, m.opts.Global.Machine.MaxAgents)
	var capErr *machine.CapacityError
	if errors.As(err, &capErr) {
		return capErr
	}
	if err != nil {
		return fmt.Errorf("take a slot under the machine's cap: %w", err)
	}
	return nil
}

func (m *Manager) confirmMachineSlot(ticket, service string) error {
	if rec := m.machineRecord(); rec != nil {
		if err := rec.Confirm(m.vesselName(), ticket, service); err != nil {
			return fmt.Errorf("record the agent of %s/%s in the machine's cap: %w", ticket, service, err)
		}
	}
	return nil
}

// adoptMachineSlot records an agent that is already running (found again after a daemon
// restart, or after the record was lost) without refusing it: it is running either way.
func (m *Manager) adoptMachineSlot(ticket, service, statePath string) error {
	if rec := m.machineRecord(); rec != nil {
		if err := rec.Adopt(m.vesselName(), ticket, service, statePath); err != nil {
			return fmt.Errorf("count the running agent of %s/%s in the machine's cap: %w", ticket, service, err)
		}
	}
	return nil
}

func (m *Manager) releaseMachineSlot(ticket, service string) error {
	if rec := m.machineRecord(); rec != nil {
		if err := rec.Release(m.vesselName(), ticket, service); err != nil {
			return fmt.Errorf("free the machine slot of %s/%s: %w", ticket, service, err)
		}
	}
	return nil
}

// warnMachine reports a failure to keep the machine's record: it never fails the
// operation it comes from (the agent runs or stops either way), but it is not silent.
func (m *Manager) warnMachine(err error) string {
	if err == nil {
		return ""
	}
	if m.opts.Warn != nil {
		m.opts.Warn("machine cap record", "err", err)
	}
	return err.Error()
}

// AdoptRunningAgents counts, under the machine's cap, every agent of this vessel whose
// pane is still alive: panes survive a daemon's death, but the slots they held went with
// it. The daemon calls it once when it starts. It returns the agents counted.
func (m *Manager) AdoptRunningAgents(ctx context.Context) (int, error) {
	if m.machineRecord() == nil || m.opts.Backend == nil {
		return 0, nil
	}
	entries, err := os.ReadDir(m.opts.Dir)
	if err != nil {
		return 0, nil
	}
	n := 0
	var errs []error
	for _, e := range entries {
		if !e.IsDir() || !domain.IsTicketDir(e.Name()) {
			continue
		}
		path := filepath.Join(m.opts.Dir, e.Name(), "state.json")
		st, err := m.opts.States.Load(path)
		if err != nil {
			continue
		}
		for name, ss := range st.Services {
			if ss.Agent.PaneID == "" {
				continue
			}
			if p, err := m.opts.Backend.Get(ctx, terminal.PaneID(ss.Agent.PaneID)); err != nil || !p.Alive {
				continue
			}
			if err := m.adoptMachineSlot(e.Name(), name, path); err != nil {
				errs = append(errs, err)
				continue
			}
			n++
		}
	}
	return n, errors.Join(errs...)
}
