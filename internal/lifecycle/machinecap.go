package lifecycle

import (
	"errors"
	"fmt"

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

func (m *Manager) confirmMachineSlot(ticket, service string) {
	if rec := m.machineRecord(); rec != nil {
		rec.Confirm(m.vesselName(), ticket, service)
	}
}

// adoptMachineSlot records an agent that is already running (found again after a daemon
// restart, or after the record was lost) without refusing it: it is running either way.
func (m *Manager) adoptMachineSlot(ticket, service, statePath string) {
	if rec := m.machineRecord(); rec != nil {
		rec.Adopt(m.vesselName(), ticket, service, statePath)
	}
}

func (m *Manager) releaseMachineSlot(ticket, service string) {
	if rec := m.machineRecord(); rec != nil {
		rec.Release(m.vesselName(), ticket, service)
	}
}
