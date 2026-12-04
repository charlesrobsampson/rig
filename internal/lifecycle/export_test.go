package lifecycle

import "context"

// BeginRound, RunRound and MarkPending let tests drive the two halves of a round apart.
func (m *Manager) BeginRound(id, by string) error          { return m.beginRound(id, by) }
func (m *Manager) RunRound(ctx context.Context, id string) { m.runRound(ctx, id) }

// SetRename replaces the rename that archives a discarded ticket, so a test can fail it.
func (m *Manager) SetRename(f func(from, to string) error) { m.rename = f }

// SetRemoveFile replaces the delete of an old transcript, so a test can fail it.
func (m *Manager) SetRemoveFile(f func(path string) error) { m.removeFile = f }

// Hold takes a ticket's lifecycle lock as a start or stop under way does.
func (m *Manager) Hold(id string) func() { return m.lock(id) }

// ServiceImageForTest is the image the agent of a service is based on.
func ServiceImageForTest(m *Manager, ticket, service string) (string, error) {
	return m.serviceImage(context.Background(), ticket, service)
}
