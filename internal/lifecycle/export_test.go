package lifecycle

import (
	"context"

	"github.com/charlesrobsampson/rig/internal/api"
)

// BeginRound, RunRound and MarkPending let tests drive the two halves of a round apart.
func (m *Manager) BeginRound(id, by string) error          { return m.beginRound(id, by) }
func (m *Manager) RunRound(ctx context.Context, id string) { m.runRound(ctx, id) }

// SetRename replaces the rename that archives a discarded ticket, so a test can fail it.
func (m *Manager) SetRename(f func(from, to string) error) { m.rename = f }

// SetRemoveFile replaces the delete of an old transcript, so a test can fail it.
func (m *Manager) SetRemoveFile(f func(path string) error) { m.removeFile = f }

// StartOnly is the launch of a relaunch, without the checks made before it.
func (m *Manager) StartOnly(ctx context.Context, id string, only map[string]string) error {
	_, err := m.start(ctx, api.TicketStartParams{ID: id}, only)
	return err
}

// Hold takes a ticket's lifecycle lock as a start or stop under way does.
func (m *Manager) Hold(id string) func() { return m.lock(id) }
