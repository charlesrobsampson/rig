package lifecycle

import (
	"context"
	"path/filepath"
	"strings"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/state"
	"github.com/charlesrobsampson/rig/internal/timeline"
)

// AskQuestion records an agent's question as the ticket's open one, so a person sees
// the ticket waiting. A newer question replaces an older one: the agent has moved on.
func (m *Manager) AskQuestion(id, service, text string) error {
	text = strings.TrimSpace(text)
	if text == "" {
		return invalid(`a question needs text: what the person must decide`)
	}
	l, unlock, err := m.begin(id)
	if err != nil {
		return err
	}
	defer unlock()
	if !hasService(l.ticket, service) {
		return invalid("ticket %q has no service %q", id, service)
	}
	at := m.opts.Clock.Now().UTC()
	err = m.opts.States.Update(l.statePath, func(s *state.State) error {
		s.Question = &state.Question{Service: service, Text: text, At: at}
		return nil
	})
	if err != nil {
		return err
	}
	m.note(l.dir, timeline.QuestionAsked, "agent:"+service, service, timeline.QuestionAskedData{Text: timeline.Excerpt(text)})
	return nil
}

// RejectRecord notes that rig refused an agent's journal record, so the ticket shows
// it. A refused question is kept as the open question, with the raw text, so a person
// can still answer it.
func (m *Manager) RejectRecord(id, service, kind, why, raw string) error {
	l, unlock, err := m.begin(id)
	if err != nil {
		return err
	}
	defer unlock()
	checker := service == domain.ReviewerService || service == domain.TesterService
	if !checker && !hasService(l.ticket, service) {
		return nil
	}
	at := m.opts.Clock.Now().UTC()
	asked := false
	err = m.opts.States.Update(l.statePath, func(s *state.State) error {
		s.Rejected = &state.Rejected{Service: service, Kind: kind, Why: why, At: at}
		// A checker's question is not a person's to answer by message.
		if kind == "question" && !checker && strings.TrimSpace(raw) != "" {
			s.Question = &state.Question{Service: service, Text: raw, At: at}
			asked = true
		}
		return nil
	})
	if err == nil && asked {
		m.note(l.dir, timeline.QuestionAsked, "agent:"+service, service, timeline.QuestionAskedData{Text: timeline.Excerpt(raw)})
	}
	return err
}

// RecordAccepted clears the rejected record the ticket shows once the same agent
// leaves a valid one. It does nothing (and writes nothing) when there is none.
func (m *Manager) RecordAccepted(id, service string) error {
	if domain.ValidateTicketID(id) != nil {
		return nil
	}
	path := filepath.Join(m.opts.Dir, id, "state.json")
	if st, err := m.opts.States.Load(path); err != nil || st.Rejected == nil || st.Rejected.Service != service {
		return nil
	}
	_, unlock, err := m.begin(id)
	if err != nil {
		return err
	}
	defer unlock()
	return m.opts.States.Update(path, func(s *state.State) error {
		if s.Rejected != nil && s.Rejected.Service == service {
			s.Rejected = nil
		}
		return nil
	})
}

// AnswerQuestion is told of a message a person sent, and delivered, to a service. It
// closes the open question when that service is the one that asked; anything else
// leaves it open. A state that cannot be written is returned, so the caller can say
// why the question is still open.
func (m *Manager) AnswerQuestion(id, service string) error {
	l, unlock, err := m.begin(id)
	if err != nil {
		return err
	}
	defer unlock()
	answered := false
	err = m.opts.States.Update(l.statePath, func(s *state.State) error {
		if s.Question != nil && s.Question.Service == service {
			s.Question = nil
			answered = true
		}
		return nil
	})
	if err != nil {
		return err
	}
	if answered {
		m.note(l.dir, timeline.QuestionAnswered, "human", service, struct{}{})
	}
	return nil
}

// Rework sends a ticket back to implement because a person found something the review
// missed. The finding is the reason of the move, which the agents are told, and the
// miss is recorded as evidence for which reviewers to add.
func (m *Manager) Rework(ctx context.Context, p api.ReworkParams) (api.TransitionResult, error) {
	finding := strings.TrimSpace(p.Finding)
	if finding == "" {
		return api.TransitionResult{}, invalid("a rework needs a finding: what the review missed")
	}
	l, unlock, err := m.begin(p.ID)
	if err != nil {
		return api.TransitionResult{}, err
	}
	defer unlock()
	switch l.state.Phase {
	case domain.PhaseTest, domain.PhaseReview, domain.PhasePush:
	default:
		return api.TransitionResult{}, invalid("ticket %q is in %s: rework sends work from test, review or push back to implement (use rig phase to move it otherwise)", p.ID, l.state.Phase)
	}
	service := ""
	if l.ticket.Review != nil {
		service = l.ticket.Review.Of
	} else if len(l.ticket.Services) == 1 {
		service = l.ticket.Services[0].Name
	}
	res, err := m.moveLocked(l, p.ID, "human", domain.PhaseImplement, finding, service)
	if err != nil {
		return res, err
	}
	m.note(l.dir, timeline.ReviewMissed, "human", service, timeline.ReviewMissedData{Finding: timeline.Excerpt(finding), Lens: strings.TrimSpace(p.Lens)})
	return res, nil
}
