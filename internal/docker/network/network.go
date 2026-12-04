// Package network creates and removes a ticket's Docker networks (docs/formats.md §7):
// `rig-<vessel>-<ticket>` for everything in the ticket, created with Docker's internal flag in
// `internal` mode (no route out), plus `rig-<vessel>-<ticket>-egress`, a normal bridge that only
// the egress proxy joins (docs/spikes/05-egress.md).
package network

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/charlesrobsampson/rig/internal/clock"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/domain"
)

// ErrConflict: a network of that name exists but is not what this ticket needs (wrong
// isolation, or not made by rig for this ticket).
var ErrConflict = errors.New("network conflict")

// Name and EgressName are the names new networks get: the vessel is in them because a
// network name is shared by every rig home on one Docker (a ticket id is only unique
// within a vessel). A network made under the older `rig-<ticket>` is still found by the
// name and id recorded in the ticket's state, never by a rebuilt name.
func Name(vessel, ticket string) string       { return "rig-" + vessel + "-" + ticket }
func EgressName(vessel, ticket string) string { return Name(vessel, ticket) + "-egress" }

// Ref is a network recorded in a ticket's state.json: the name and id it had when made.
type Ref struct{ Name, ID string }

// Recorded is what a ticket's state says about its networks; the zero value is none.
type Recorded struct {
	Main   Ref
	Egress Ref
}

// Networks are what a ticket has. Egress is nil unless the mode is internal.
type Networks struct {
	Main   docker.NetworkInfo
	Egress *docker.NetworkInfo
}

type Manager struct {
	d     docker.Docker
	clock clock.Clock
	// DetachTimeout is how long Remove waits for containers to leave (default 15s).
	DetachTimeout time.Duration
	// Vessel is the vessel new networks are named for (default "default").
	Vessel string
	// Poll is how often it looks again (default 250ms).
	Poll time.Duration
}

func New(d docker.Docker, c clock.Clock) *Manager {
	if c == nil {
		c = clock.Real()
	}
	return &Manager{d: d, clock: c, Vessel: "default", DetachTimeout: 15 * time.Second, Poll: 250 * time.Millisecond}
}

// Ensure makes the ticket's networks exist for the mode and returns them. It is safe to
// repeat: a network that is already there is reused. One that exists with the wrong
// isolation (an `internal` flag that does not match the mode) is an error, never
// silently kept, because a sandbox that is not isolated is the one failure that matters.
func (m *Manager) Ensure(ctx context.Context, ticket string, mode domain.NetworkMode, rec Recorded) (Networks, error) {
	internal := mode == domain.NetworkInternal
	main, err := m.ensureOne(ctx, rec.Main, docker.NetworkSpec{Name: Name(m.Vessel, ticket), Internal: internal, Labels: docker.Labels(ticket, "", docker.RoleNetwork)})
	if err != nil {
		return Networks{}, err
	}
	nets := Networks{Main: main}
	if internal {
		egress, err := m.ensureOne(ctx, rec.Egress, docker.NetworkSpec{Name: EgressName(m.Vessel, ticket), Labels: docker.Labels(ticket, "", docker.RoleNetwork)})
		if err != nil {
			return Networks{}, err
		}
		nets.Egress = &egress
	}
	return nets, nil
}

// kept returns the network a ticket recorded when it is still there and is the
// ticket's own, so a ticket started under an older name keeps its network while it is
// in use. Anything else (gone, or taken by another home or ticket) is not kept.
func (m *Manager) kept(ctx context.Context, ref Ref, ticket string) (docker.NetworkInfo, bool) {
	if ref.ID == "" {
		return docker.NetworkInfo{}, false
	}
	info, err := m.d.InspectNetwork(ctx, ref.ID)
	if err != nil || info.Labels[docker.LabelTicket] != ticket {
		return docker.NetworkInfo{}, false
	}
	return info, true
}

func (m *Manager) ensureOne(ctx context.Context, rec Ref, spec docker.NetworkSpec) (docker.NetworkInfo, error) {
	info, err := m.d.InspectNetwork(ctx, spec.Name)
	if old, ok := m.kept(ctx, rec, spec.Labels[docker.LabelTicket]); ok {
		info, err, spec.Name = old, nil, old.Name
	}
	if errors.Is(err, docker.ErrNotFound) {
		info, err = m.d.CreateNetwork(ctx, spec)
		if errors.Is(err, docker.ErrExists) { // another start created it between the two calls
			info, err = m.d.InspectNetwork(ctx, spec.Name)
		}
	}
	if err != nil {
		return docker.NetworkInfo{}, fmt.Errorf("network %s: %w", spec.Name, err)
	}
	if info.Internal != spec.Internal {
		return docker.NetworkInfo{}, fmt.Errorf("%w: network %s exists with internal=%v but this ticket needs internal=%v; stop the ticket (or remove the network) and start again", ErrConflict, spec.Name, info.Internal, spec.Internal)
	}
	if info.Labels[docker.LabelTicket] != spec.Labels[docker.LabelTicket] {
		return docker.NetworkInfo{}, fmt.Errorf("%w: network %s exists but was not created by rig for ticket %q; rig will not use or remove it", ErrConflict, spec.Name, spec.Labels[docker.LabelTicket])
	}
	return info, nil
}

// Remove deletes the ticket's networks (the egress one first): the ones recorded in its
// state, by id, and the ones named for the vessel when nothing is recorded. Containers
// still attached are given DetachTimeout to leave, then the error names them. Removing
// what is already gone is fine.
func (m *Manager) Remove(ctx context.Context, ticket string, rec Recorded) error {
	egress, main := rec.Egress.ID, rec.Main.ID
	if egress == "" {
		egress = EgressName(m.Vessel, ticket)
	}
	if main == "" {
		main = Name(m.Vessel, ticket)
	}
	for _, name := range []string{egress, main} {
		if err := m.removeOne(ctx, name, ticket); err != nil {
			return err
		}
	}
	return nil
}

func (m *Manager) removeOne(ctx context.Context, name, ticket string) error {
	deadline := m.clock.After(m.DetachTimeout)
	for {
		info, err := m.d.InspectNetwork(ctx, name)
		if errors.Is(err, docker.ErrNotFound) {
			return nil
		}
		if err != nil {
			return fmt.Errorf("network %s: %w", name, err)
		}
		if info.Labels[docker.LabelTicket] != ticket {
			return fmt.Errorf("%w: network %s was not created by rig for ticket %q; rig will not remove it", ErrConflict, name, ticket)
		}
		err = m.d.RemoveNetwork(ctx, info.ID)
		if err == nil || errors.Is(err, docker.ErrNotFound) {
			return nil
		}
		if !errors.Is(err, docker.ErrInUse) {
			return fmt.Errorf("network %s: %w", name, err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-deadline:
			return fmt.Errorf("network %s is still in use by %s: %w", name, m.attached(ctx, info.ID), err)
		case <-m.clock.After(m.Poll):
		}
	}
}

func (m *Manager) attached(ctx context.Context, id string) string {
	info, err := m.d.InspectNetwork(ctx, id)
	if err != nil || len(info.Containers) == 0 {
		return "containers that have not detached yet"
	}
	names := make([]string, 0, len(info.Containers))
	for _, c := range info.Containers {
		if ci, err := m.d.InspectContainer(ctx, c); err == nil {
			names = append(names, ci.Name)
		} else {
			names = append(names, c)
		}
	}
	return strings.Join(names, ", ")
}
