// Package supervisor keeps each service's agent state current. The authority is what
// the agent's own hooks report (agent.event); the terminal backend supplies pane
// facts (is it alive) and a screen guess that only fills gaps. Changes are written to
// state.json and announced as agent.state events (docs/spikes/03-tmux.md §2).
package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/clock"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/events"
	"github.com/charlesrobsampson/rig/internal/journal"
	"github.com/charlesrobsampson/rig/internal/state"
	"github.com/charlesrobsampson/rig/internal/terminal"
	"github.com/charlesrobsampson/rig/internal/timeline"
)

type Options struct {
	Dir     string // the tickets directory
	States  *state.Manager
	Backend terminal.Backend
	Bus     *events.Bus
	Clock   clock.Clock // nil means the real clock
	// Timeline, when set, gets a journal.recorded entry for every record journaled.
	Timeline *timeline.Log
	Logger   *slog.Logger
	Interval time.Duration // between polls (default 2s)
	// HookTTL is how long a hook report outranks the screen guess (default 5m).
	HookTTL time.Duration
	// MaxBackoff caps the wait after repeated backend failures (default 30s).
	MaxBackoff time.Duration
	// PhaseRequest receives an agent's journal record of kind transition.request, for a
	// human to act on; its error is journaled as record.rejected. Nil ignores requests.
	PhaseRequest func(ticket, service string, to domain.Phase, reason string) error
	// Question receives an agent's journal record of kind question; its error is
	// journaled as record.rejected. Nil ignores questions.
	Question func(ticket, service, text string) error
	// Review receives every other record after it is journaled; the review loop acts on
	// its own kinds (review.ready, review.result, review.reply, verdict) and ignores the
	// rest. Its error is recorded as a record.rejected record.
	Review func(ticket, service, kind, text string, data json.RawMessage) error
	// Tell types a message from rig into an agent, queued while the agent cannot take
	// it. It tells an agent why a record of its was rejected; nil tells no one.
	Tell func(ticket, service, text string)
	// Rejected is told of each record rig refused (kind when known, why, the raw text
	// cut at 2,000 bytes), so the ticket can show it; Accepted of each valid record, so
	// the ticket can stop showing it. Either may be nil.
	Rejected func(ticket, service, kind, why, raw string)
	Accepted func(ticket, service string)
}

type Supervisor struct {
	opts Options

	mu    sync.Mutex
	hooks map[key]hookReport
	// offsets is how far into each container agent's events file has been read.
	offsets map[key]int64
	// journalMu serializes journal appends and their offsets: the poll loop and
	// agent.record calls both write.
	journalMu sync.Mutex
}

type key struct{ ticket, service string }

type hookReport struct {
	state domain.AgentState
	at    time.Time
	ready bool
}

func New(o Options) *Supervisor {
	if o.Clock == nil {
		o.Clock = clock.Real()
	}
	if o.Logger == nil {
		o.Logger = slog.New(slog.NewTextHandler(io.Discard, nil))
	}
	if o.Interval == 0 {
		o.Interval = 2 * time.Second
	}
	if o.HookTTL == 0 {
		o.HookTTL = 5 * time.Minute
	}
	if o.MaxBackoff == 0 {
		o.MaxBackoff = 30 * time.Second
	}
	return &Supervisor{opts: o, hooks: map[key]hookReport{}, offsets: map[key]int64{}}
}

func invalid(format string, args ...any) *api.Error {
	return &api.Error{Code: api.CodeInvalid, Message: fmt.Sprintf(format, args...)}
}

// Report handles agent.event: it records what the agent says and applies it at once.
func (s *Supervisor) Report(ctx context.Context, p api.AgentEventParams) error {
	if p.State == "cost" {
		return s.reportCost(p)
	}
	var st domain.AgentState
	ready := false
	switch p.State {
	case "ready":
		st, ready = domain.AgentIdle, true
	case "working", "blocked", "idle", "exited":
		st = domain.AgentState(p.State)
	default:
		return invalid("agent state %q is not one of ready, working, blocked, idle, exited", p.State)
	}
	if err := domain.ValidateTicketID(p.Ticket); err != nil {
		return invalid("%v", err)
	}
	statePath := filepath.Join(s.opts.Dir, p.Ticket, "state.json")
	if _, err := os.Stat(statePath); err != nil {
		return &api.Error{Code: api.CodeNotFound, Message: fmt.Sprintf("ticket %q not found", p.Ticket)}
	}
	current, err := s.opts.States.Load(statePath)
	if err != nil {
		return err
	}
	svc, ok := current.Services[p.Service]
	if !ok {
		return &api.Error{Code: api.CodeNotFound, Message: fmt.Sprintf("ticket %q has no service %q", p.Ticket, p.Service)}
	}

	k := key{p.Ticket, p.Service}
	s.mu.Lock()
	prev := s.hooks[k]
	s.hooks[k] = hookReport{state: st, at: s.opts.Clock.Now(), ready: ready || prev.ready}
	s.mu.Unlock()

	// The pane tells whether the agent can still be talking: a report from a dead pane
	// is a leftover, and a backend that cannot answer must not fail the hook.
	var pane *terminal.Pane
	if svc.Agent.PaneID != "" {
		if got, err := s.opts.Backend.Get(ctx, terminal.PaneID(svc.Agent.PaneID)); err == nil {
			pane = &got
		} else if errors.Is(err, terminal.ErrNotFound) {
			pane = &terminal.Pane{Alive: false}
		}
	}
	return s.apply(statePath, p.Ticket, p.Service, pane)
}

// maxCostUSD bounds a reported cost: anything above is a broken report, not a bill.
const maxCostUSD = 1_000_000

// reportCost records what the harness says the agent has spent. It touches nothing but
// the cost: it is not a sign of life, so it does not move the agent's state.
func (s *Supervisor) reportCost(p api.AgentEventParams) error {
	if p.CostUSD == nil || math.IsNaN(*p.CostUSD) || math.IsInf(*p.CostUSD, 0) || *p.CostUSD < 0 || *p.CostUSD > maxCostUSD {
		return invalid("a cost report needs cost_usd between 0 and %d", maxCostUSD)
	}
	if err := domain.ValidateTicketID(p.Ticket); err != nil {
		return invalid("%v", err)
	}
	statePath := filepath.Join(s.opts.Dir, p.Ticket, "state.json")
	if _, err := os.Stat(statePath); err != nil {
		return &api.Error{Code: api.CodeNotFound, Message: fmt.Sprintf("ticket %q not found", p.Ticket)}
	}
	usd := *p.CostUSD
	changed := false
	err := s.opts.States.Update(statePath, func(st *state.State) error {
		changed = false
		ss, ok := st.Services[p.Service]
		if !ok {
			return &api.Error{Code: api.CodeNotFound, Message: fmt.Sprintf("ticket %q has no service %q", p.Ticket, p.Service)}
		}
		changed = ss.Agent.Cost == nil || math.Round(ss.Agent.Cost.USD*100) != math.Round(usd*100)
		if ss.Agent.Cost != nil && ss.Agent.Cost.USD == usd {
			return errNoChange // the harness repeats itself; nothing to write
		}
		ss.Agent.Cost = &state.Cost{USD: usd, At: s.opts.Clock.Now().UTC()}
		st.Services[p.Service] = ss
		return nil
	})
	if err != nil && err != errNoChange {
		return err
	}
	if changed && s.opts.Bus != nil {
		return s.opts.Bus.Publish(api.EventAgentCost, p.Ticket, p.Service, api.AgentCostData{USD: usd})
	}
	return nil
}

// Ready says whether the service's agent has reported that its interface is up, so
// typed input will not be lost. It forgets on exit or when the daemon restarts.
func (s *Supervisor) Ready(ticket, service string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	h, ok := s.hooks[key{ticket, service}]
	return ok && h.ready && h.state != domain.AgentExited
}

// merge decides a service's state. A dead pane is exited. A hook report outranks
// everything while fresh; later the screen guess may overrule it. With neither, the
// recorded state stands (it was a hook report from before a daemon restart), except
// that "exited" cannot describe a pane that is alive.
func (s *Supervisor) merge(h *hookReport, pane *terminal.Pane, recorded domain.AgentState) domain.AgentState {
	if pane != nil && !pane.Alive {
		return domain.AgentExited
	}
	guess := domain.AgentUnknown
	if pane != nil {
		guess = pane.Heuristic
	}
	switch {
	case h != nil && s.opts.Clock.Now().Sub(h.at) <= s.opts.HookTTL:
		return h.state
	case guess != domain.AgentUnknown:
		return guess
	case h != nil:
		return h.state
	case recorded == domain.AgentExited:
		return domain.AgentUnknown
	}
	return recorded
}

func (s *Supervisor) apply(statePath, ticket, service string, pane *terminal.Pane) error {
	s.mu.Lock()
	var h *hookReport
	if r, ok := s.hooks[key{ticket, service}]; ok {
		h = &r
	}
	s.mu.Unlock()

	var previous, next domain.AgentState
	err := s.opts.States.Update(statePath, func(st *state.State) error {
		svc, ok := st.Services[service]
		if !ok {
			return errNoChange // the service left the ticket since we looked
		}
		previous = svc.Agent.State
		next = s.merge(h, pane, previous)
		if next == previous {
			return errNoChange
		}
		svc.Agent.State = next
		if next != domain.AgentExited {
			svc.Agent.LiveState = next
		}
		svc.Agent.EndedByHook = next == domain.AgentExited && h != nil && h.state == domain.AgentExited
		if next == domain.AgentIdle {
			svc.Agent.IdleSince = s.opts.Clock.Now().UTC()
		} else {
			svc.Agent.IdleSince = time.Time{}
		}
		st.Services[service] = svc
		return nil
	})
	if errors.Is(err, errNoChange) {
		return nil
	}
	if err != nil {
		return err
	}
	return s.opts.Bus.Publish(api.EventAgentState, ticket, service, api.AgentStateData{State: next, Previous: previous})
}

// errNoChange makes Update skip the write when nothing differs.
var errNoChange = errors.New("no change")

// Poll reconciles every launched agent with the backend once. It asks the backend only
// when some agent has a pane to ask about.
func (s *Supervisor) Poll(ctx context.Context) error {
	entries, err := os.ReadDir(s.opts.Dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	type watched struct {
		ticket, service, path, pane string
	}
	var work []watched
	for _, e := range entries {
		if !e.IsDir() || !domain.IsTicketDir(e.Name()) {
			continue
		}
		path := filepath.Join(s.opts.Dir, e.Name(), "state.json")
		st, err := s.opts.States.Load(path)
		if err != nil || st.Phase == domain.PhaseDone {
			continue // an unreadable or finished ticket has nothing to watch
		}
		for name, svc := range st.Services {
			if svc.Agent.PaneID != "" {
				work = append(work, watched{e.Name(), name, path, svc.Agent.PaneID})
			}
		}
	}
	if len(work) == 0 {
		return nil
	}
	for _, w := range work {
		s.readEvents(ctx, w.ticket, w.service)
	}

	panes, err := s.opts.Backend.List(ctx)
	if err != nil {
		return fmt.Errorf("list panes: %w", err)
	}
	byID := make(map[terminal.PaneID]terminal.Pane, len(panes))
	for _, p := range panes {
		byID[p.ID] = p
	}
	for _, w := range work {
		pane, ok := byID[terminal.PaneID(w.pane)]
		if !ok {
			pane = terminal.Pane{ID: terminal.PaneID(w.pane)} // gone: Alive is false
		}
		if err := s.apply(w.path, w.ticket, w.service, &pane); err != nil {
			s.opts.Logger.Warn("update agent state", "ticket", w.ticket, "service", w.service, "err", err)
		}
	}
	return nil
}

// Run polls until ctx is cancelled. After a failed poll it waits longer each time, up to
// MaxBackoff, and returns to the normal interval once a poll succeeds.
func (s *Supervisor) Run(ctx context.Context) {
	delay := s.opts.Interval
	failing := false
	for {
		timer := s.opts.Clock.NewTimer(delay)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C():
		}
		if err := s.Poll(ctx); err != nil {
			if ctx.Err() != nil {
				return
			}
			if !failing {
				s.opts.Logger.Warn("supervisor cannot reach the terminal backend; backing off", "err", err)
			}
			failing = true
			delay = min(max(delay*2, s.opts.Interval), s.opts.MaxBackoff)
			continue
		}
		if failing {
			s.opts.Logger.Info("supervisor reached the terminal backend again")
		}
		failing, delay = false, s.opts.Interval
	}
}

// EventsFile is where a container agent's hooks append their reports, one state per
// line (the agent cannot reach the daemon, so it writes to a mounted directory).
func EventsFile(ticketsDir, ticket, service string) string {
	return filepath.Join(ticketsDir, ticket, ".rig-events", service, "events.log")
}

// readEvents applies the new lines of a service's events file: state and cost lines as
// hook reports, record lines into the ticket's journal. The first time a file is seen
// only its last state and cost count: older lines are history that a restarted daemon
// must not replay as a string of state changes. Records are different: each is
// journaled exactly once, from an offset kept on disk.
func (s *Supervisor) readEvents(ctx context.Context, ticket, service string) {
	path := EventsFile(s.opts.Dir, ticket, service)
	data, err := os.ReadFile(path)
	if err != nil {
		return
	}
	end := bytes.LastIndexByte(data, '\n') + 1 // only complete lines
	s.journalEvents(ticket, service, data[:end])

	k := key{ticket, service}
	s.mu.Lock()
	offset, seen := s.offsets[k]
	s.mu.Unlock()
	if seen && int64(len(data)) < offset {
		offset = 0 // the file was truncated: a new agent run
	}
	if end == 0 || int64(end) <= offset && seen {
		return
	}
	var chunk []string
	for _, line := range strings.Split(strings.TrimSuffix(string(data[offset:end]), "\n"), "\n") {
		if !journal.IsRecordLine(line) {
			chunk = append(chunk, line)
		}
	}
	if !seen {
		chunk = lastOfEachKind(chunk)
	}
	s.mu.Lock()
	s.offsets[k] = int64(end)
	s.mu.Unlock()
	for _, line := range chunk {
		if line = strings.TrimSpace(line); line != "" {
			p := api.AgentEventParams{Ticket: ticket, Service: service, State: line}
			if usd, ok := parseCostLine(line); ok {
				p.State, p.CostUSD = "cost", &usd
			}
			if err := s.Report(ctx, p); err != nil {
				s.opts.Logger.Debug("ignored an agent event", "ticket", ticket, "service", service, "line", line, "err", err)
			}
		}
	}
}

// journalEvents journals the record lines of complete that it has not journaled before.
// The offset is saved after the records are appended, so a crash in between repeats
// records rather than losing them.
func (s *Supervisor) journalEvents(ticket, service string, complete []byte) {
	ticketDir := filepath.Join(s.opts.Dir, ticket)
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	offset := journal.Offset(ticketDir, service)
	if offset > int64(len(complete)) {
		offset = 0 // the file was truncated: a new agent run
	}
	if offset == int64(len(complete)) {
		return
	}
	for _, line := range strings.Split(strings.TrimSuffix(string(complete[offset:]), "\n"), "\n") {
		if !journal.IsRecordLine(line) {
			continue
		}
		line = strings.TrimSpace(line)
		entry, err := journal.Parse(line)
		if err != nil {
			s.rejectRecord(ticketDir, ticket, service, rawKind(line), line, err)
			continue
		}
		if s.appendRecord(ticketDir, ticket, service, api.JournalSourceContainer, entry) == nil {
			s.acted(ticketDir, ticket, service, entry, line, s.act(ticket, service, entry))
		}
	}
	if err := journal.SetOffset(ticketDir, service, int64(len(complete))); err != nil {
		s.opts.Logger.Warn("save the journal offset", "ticket", ticket, "service", service, "err", err)
	}
}

// rejectedQuote bounds how much of a refused line rig keeps in the journal: enough to
// see what the agent tried (a whole question), never a copy of something huge.
const rejectedQuote = 2000

// toldQuote is how much of it is typed back to the agent, which has it in its own history.
const toldQuote = 200

var kindInLine = regexp.MustCompile(`"kind"\s*:\s*"([a-z][a-z0-9_.-]{0,63})"`)

// rawKind finds the kind of a record that does not parse (cut-off JSON), if it got that far.
func rawKind(line string) string {
	if m := kindInLine.FindStringSubmatch(line); m != nil {
		return m[1]
	}
	return ""
}

func cut(s string, n int) string {
	if len(s) > n {
		s = s[:n]
	}
	return strings.ToValidUTF8(s, "")
}

// acted finishes a record that was journaled: an error from whoever acts on it makes
// it rejected, otherwise it clears an earlier rejection from the same agent.
func (s *Supervisor) acted(ticketDir, ticket, service string, e journal.Entry, line string, err error) {
	if err != nil {
		s.rejectRecord(ticketDir, ticket, service, e.Kind, line, err)
		return
	}
	if s.opts.Accepted != nil {
		s.opts.Accepted(ticket, service)
	}
}

// rejectRecord journals why an agent's record was refused, shows it on the ticket, and
// types the reason into the agent, so a mistake is neither silent nor lost.
func (s *Supervisor) rejectRecord(ticketDir, ticket, service, kind, line string, why error) {
	quote := cut(line, rejectedQuote)
	data, _ := json.Marshal(map[string]string{"line": quote})
	s.appendRecord(ticketDir, ticket, service, api.JournalSourceRig, journal.Entry{Kind: "record.rejected", Text: why.Error(), Data: data})
	if s.opts.Rejected != nil {
		s.opts.Rejected(ticket, service, kind, why.Error(), quote)
	}
	// A review.ready from the coder is refused with its own explanation (the review
	// loop types it), so it is not told twice.
	coderReady := kind == "review.ready" && service != domain.ReviewerService && service != domain.TesterService
	if s.opts.Tell != nil && !coderReady {
		s.opts.Tell(ticket, service, fmt.Sprintf("Your journal record was rejected: %s\nIt began: %s\nWrite the JSON to a file with a quoted heredoc (cat > /tmp/record.json <<'EOF' ... EOF), check it is one valid JSON object, and journal it again with: rig agent-event --file /tmp/record.json", why.Error(), cut(line, toldQuote)))
	}
}

func (s *Supervisor) appendRecord(ticketDir, ticket, service string, source api.JournalSource, e journal.Entry) error {
	r := api.JournalRecord{At: s.opts.Clock.Now().UTC(), Ticket: ticket, Service: service, Source: source, Kind: e.Kind, Text: e.Text, Data: e.Data}
	if err := journal.Append(ticketDir, r); err != nil {
		s.opts.Logger.Warn("journal a record", "ticket", ticket, "service", service, "err", err)
		return err
	}
	s.opts.Timeline.Append(ticketDir, timeline.Entry{Kind: timeline.JournalRecorded, By: recordedBy(source, service), Service: service,
		Data: timeline.Data(timeline.JournalRecordedData{Kind: e.Kind, Text: timeline.Excerpt(e.Text)})})
	if s.opts.Bus != nil {
		s.opts.Bus.Publish(api.EventAgentRecord, ticket, service, api.AgentRecordData{Kind: e.Kind, Text: e.Text})
	}
	return nil
}

// Record handles agent.record: a host agent adds a record to its ticket's journal.
func (s *Supervisor) Record(ctx context.Context, p api.AgentRecordParams) error {
	entry := journal.Entry{Kind: p.Kind, Text: p.Text, Data: p.Data}
	if err := entry.Validate(); err != nil {
		return invalid("%v", err)
	}
	if err := domain.ValidateTicketID(p.Ticket); err != nil {
		return invalid("%v", err)
	}
	statePath := filepath.Join(s.opts.Dir, p.Ticket, "state.json")
	if _, err := os.Stat(statePath); err != nil {
		return &api.Error{Code: api.CodeNotFound, Message: fmt.Sprintf("ticket %q not found", p.Ticket)}
	}
	current, err := s.opts.States.Load(statePath)
	if err != nil {
		return err
	}
	if _, ok := current.Services[p.Service]; !ok {
		return &api.Error{Code: api.CodeNotFound, Message: fmt.Sprintf("ticket %q has no service %q", p.Ticket, p.Service)}
	}
	s.journalMu.Lock()
	defer s.journalMu.Unlock()
	ticketDir := filepath.Join(s.opts.Dir, p.Ticket)
	if err := s.appendRecord(ticketDir, p.Ticket, p.Service, api.JournalSourceHost, entry); err != nil {
		return err
	}
	line, _ := json.Marshal(entry)
	s.acted(ticketDir, p.Ticket, p.Service, entry, string(line), s.act(p.Ticket, p.Service, entry))
	return nil
}

// TransitionRequestKind is the record kind an agent leaves to ask for a phase
// (docs/formats.md §14).
const TransitionRequestKind = "transition.request"

// QuestionKind is the record kind an agent leaves to ask a person something.
const QuestionKind = "question"

// act hands a journaled record to whoever acts on its kind.
func (s *Supervisor) act(ticket, service string, e journal.Entry) error {
	if e.Kind == TransitionRequestKind {
		return s.askForPhase(ticket, service, e)
	}
	if e.Kind == QuestionKind && s.opts.Question != nil {
		return s.opts.Question(ticket, service, e.Text)
	}
	if s.opts.Review != nil {
		return s.opts.Review(ticket, service, e.Kind, e.Text, e.Data)
	}
	return nil
}

// askForPhase hands a transition.request record on; any other record is left alone.
func (s *Supervisor) askForPhase(ticket, service string, e journal.Entry) error {
	if e.Kind != TransitionRequestKind || s.opts.PhaseRequest == nil {
		return nil
	}
	var d struct {
		To     string `json:"to"`
		Reason string `json:"reason"`
	}
	if len(e.Data) > 0 {
		if err := json.Unmarshal(e.Data, &d); err != nil {
			return fmt.Errorf("a transition.request needs data like {\"to\": \"implement\", \"reason\": \"...\"}: %v", err)
		}
	}
	if d.To == "" {
		return errors.New(`a transition.request needs data like {"to": "implement", "reason": "..."}`)
	}
	to := domain.Phase(d.To)
	if !to.Valid() {
		return fmt.Errorf("%q is not a phase (plan, implement, test, review, push, done)", d.To)
	}
	return s.opts.PhaseRequest(ticket, service, to, d.Reason)
}

// Journal handles journal.list: the records of one ticket, or of every ticket.
func (s *Supervisor) Journal(p api.JournalListParams) (api.JournalListResult, error) {
	if p.Limit < 0 {
		return api.JournalListResult{}, invalid("limit must be 0 (all) or more, got %d", p.Limit)
	}
	var tickets []string
	if p.Ticket != "" {
		if err := domain.ValidateTicketID(p.Ticket); err != nil {
			return api.JournalListResult{}, invalid("%v", err)
		}
		if info, err := os.Stat(filepath.Join(s.opts.Dir, p.Ticket)); err != nil || !info.IsDir() {
			return api.JournalListResult{}, &api.Error{Code: api.CodeNotFound, Message: fmt.Sprintf("ticket %q not found", p.Ticket)}
		}
		tickets = []string{p.Ticket}
	} else {
		entries, err := os.ReadDir(s.opts.Dir)
		if err != nil && !os.IsNotExist(err) {
			return api.JournalListResult{}, err
		}
		for _, e := range entries {
			if e.IsDir() && domain.IsTicketDir(e.Name()) {
				tickets = append(tickets, e.Name())
			}
		}
	}
	var all []api.JournalRecord
	for _, t := range tickets {
		records, err := journal.Read(filepath.Join(s.opts.Dir, t))
		if err != nil {
			return api.JournalListResult{}, fmt.Errorf("read the journal of %s: %w", t, err)
		}
		all = append(all, records...)
	}
	out := journal.Filter(all, p)
	if out == nil {
		out = []api.JournalRecord{}
	}
	return api.JournalListResult{Records: out}, nil
}

// parseCostLine reads a "cost 0.42" line of a container agent's events file.
func parseCostLine(line string) (float64, bool) {
	rest, ok := strings.CutPrefix(line, "cost ")
	if !ok {
		return 0, false
	}
	usd, err := strconv.ParseFloat(strings.TrimSpace(rest), 64)
	return usd, err == nil
}

// lastOfEachKind keeps the last state line and the last cost line of history that a
// restarted daemon sees for the first time: the current state and the current cost, not
// a replay of every change.
func lastOfEachKind(lines []string) []string {
	lastState, lastCost := "", ""
	for _, l := range lines {
		l = strings.TrimSpace(l)
		if _, ok := parseCostLine(l); ok {
			lastCost = l
		} else if l != "" {
			lastState = l
		}
	}
	var out []string
	if lastState != "" {
		out = append(out, lastState)
	}
	if lastCost != "" {
		out = append(out, lastCost)
	}
	return out
}

// recordedBy says who wrote a journal record: the agent, or rig for the record it
// writes itself when it refuses one.
func recordedBy(source api.JournalSource, service string) string {
	if source == api.JournalSourceRig {
		return "rig"
	}
	return "agent:" + service
}
