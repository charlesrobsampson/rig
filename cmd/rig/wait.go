package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/spf13/cobra"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/client"
	"github.com/charlesrobsampson/rig/internal/clock"
	"github.com/charlesrobsampson/rig/internal/domain"
)

// waitRetry is how long rig wait lets a broken event stream rest before it subscribes again.
const waitRetry = time.Second

// waitMaxBackoff caps the rest between attempts to reach a daemon that is away.
const waitMaxBackoff = 30 * time.Second

// nextBackoff doubles the rest after a failed attempt, up to waitMaxBackoff.
func nextBackoff(d time.Duration) time.Duration {
	return min(d*2, waitMaxBackoff)
}

// lostConnection says whether err is a daemon that went away mid-conversation, which
// a new connection mends (as opposed to the daemon answering with an error).
func lostConnection(err error) bool {
	var e *api.Error
	return errors.As(err, &e) && e.Code == api.CodeNotRunning
}

// waitVessel is one daemon a wait watches: a connection for questions, one for the
// event stream, both replaced when the daemon restarts.
type waitVessel struct {
	on   *app
	ids  []string
	clk  clock.Clock
	subC *client.Client

	mu sync.Mutex
	c  *client.Client

	dialMu sync.Mutex // one redial at a time, so the daemon is started once
}

// redial connects again. With rest it lets the connection rest first. A connect that
// fails is tried again after a growing rest (waitRetry doubling up to waitMaxBackoff)
// until ctx ends, except an error that waiting cannot mend: the daemon could not be
// started (see client.IsPermanent), which is returned at once.
func (v *waitVessel) redial(ctx context.Context, rest bool) (*client.Client, error) {
	v.dialMu.Lock()
	defer v.dialMu.Unlock()
	delay := waitRetry
	for {
		if rest {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-v.clk.After(delay):
			}
			delay = nextBackoff(delay)
		}
		rest = true
		c, err := v.on.connect(ctx, true)
		if err == nil {
			return c, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if client.IsPermanent(err) {
			return nil, err
		}
	}
}

// call asks the daemon, and when the connection was lost (the daemon restarted) connects
// again and asks again.
func (v *waitVessel) call(ctx context.Context, method string, params, result any) error {
	for {
		v.mu.Lock()
		c := v.c
		v.mu.Unlock()
		err := c.Call(ctx, method, params, result)
		if err == nil || !lostConnection(err) || ctx.Err() != nil {
			return err
		}
		next, rerr := v.redial(ctx, false)
		if rerr != nil {
			return rerr
		}
		v.mu.Lock()
		if v.c == c { // another look may have replaced it already
			v.c = next
		} else {
			next.Close()
		}
		v.mu.Unlock()
		c.Close()
	}
}

type waitResult struct {
	// Ticket is the ticket that matched, as it was named ("t1" or "osmo/t1").
	Ticket  string             `json:"ticket"`
	Matched string             `json:"matched"` // record, phase_request, question, phase or review
	Record  *api.JournalRecord `json:"record,omitempty"`
	Summary api.TicketSummary  `json:"summary"`
}

func newWaitCmd(a *app) *cobra.Command {
	var kinds, phases, reviews []string
	var request, question, fresh bool
	var timeout time.Duration
	cmd := &cobra.Command{
		Use:   "wait <ticket>...",
		Short: "Wait until something happens to a ticket (or to any of several)",
		Long: `Waits until any of the given things is true, prints it, and exits 0; exits 1 on
--timeout. --record waits for a new journal record of that kind (one left after wait
started; several kinds, repeated or comma-separated: "--record note,question" ends on
either); --phase-request for an agent's open request to move the ticket; --question for
an agent's open question to a person (until a message answers it); --phase for
the ticket to be in that phase; --review for its review loop to reach that status
(reviewing, fixing, passed, stopped or awaiting_ready). --phase and --review take several values,
repeated or comma-separated: "--review passed,stopped" ends on either. States already
true count at once, except a phase request or question with --new, which must be made
after the wait starts (to wait for the next one after answering). --new also makes
--review end only on a verdict reached after the wait started: a later round's, or a later
decision on the same round, not the one already standing. A review that reads awaiting_ready
because the daemon restarted keeps its old time, so --new does not end on it.

Several tickets: it ends on the first that matches and names it. A ticket can name its
vessel, so one wait can watch several: rig wait osmo/t14 jybe/j02 --review passed.`,
		Args: usageArgs(cobra.MinimumNArgs(1)),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(kinds) == 0 && !request && !question && len(phases) == 0 && len(reviews) == 0 {
				return usageError(errors.New("say what to wait for: --record, --phase-request, --question, --phase or --review"))
			}
			for _, p := range phases {
				if !domain.Phase(p).Valid() {
					return usageError(fmt.Errorf("%q is not a phase", p))
				}
			}
			for _, r := range reviews {
				if !domain.ReviewStatus(r).Valid() {
					return usageError(fmt.Errorf("%q is not a review status (reviewing, fixing, passed, stopped or awaiting_ready)", r))
				}
			}
			// Each ticket may be on its own vessel; one connection per vessel for questions
			// and one more for its event stream.
			type target struct {
				label, id string
				v         *waitVessel
			}
			clk := a.deps.clock
			if clk == nil {
				clk = clock.Real()
			}
			var targets []target
			vessels := map[string]*waitVessel{}
			defer func() {
				for _, v := range vessels {
					v.mu.Lock()
					v.c.Close()
					v.mu.Unlock()
					v.subC.Close()
				}
			}()
			for _, arg := range args {
				on, id, err := a.ticketRef(arg)
				if err != nil {
					return err
				}
				v, ok := vessels[on.configPath]
				if !ok {
					v = &waitVessel{on: on, clk: clk}
					if v.c, err = on.connect(cmd.Context(), true); err != nil {
						return err
					}
					vessels[on.configPath] = v
					if v.subC, err = on.connect(cmd.Context(), true); err != nil {
						return err
					}
				}
				v.ids = append(v.ids, id)
				targets = append(targets, target{label: arg, id: id, v: v})
			}
			since := clk.Now()
			deadline := clk.After(timeout)

			// Subscribe before the first look, so a change between the look and the wait
			// cannot be missed: whatever happens after the subscription is an event, and
			// whatever happened before it is in the state the look reads.
			ctx, cancel := context.WithCancel(cmd.Context())
			defer cancel()
			// The wait's own timeout is the only thing that ends an attempt to reach a daemon
			// that is away: it cancels everything and is reported as a timeout.
			timedOut := make(chan struct{})
			go func() {
				select {
				case <-deadline:
					close(timedOut)
					cancel()
				case <-ctx.Done():
				}
			}()
			ended := func(err error) error {
				select {
				case <-timedOut:
					return fmt.Errorf("timed out after %s", timeout)
				default:
					return err
				}
			}
			wake := make(chan struct{}, 1)
			failed := make(chan error, len(vessels))
			ready := make(chan struct{}, len(vessels))
			for _, v := range vessels {
				go func(v *waitVessel) {
					c, first := v.subC, true
					defer func() { c.Close() }() // whichever connection is current when it ends
					seen := map[string]int{}     // the last timeline entry seen per ticket, to resubscribe from
					for {
						params := api.EventsSubscribeParams{Tickets: v.ids}
						if len(seen) > 0 {
							params.Since = map[string]int{}
							for id, seq := range seen {
								params.Since[id] = seq
							}
						}
						err := c.Stream(ctx, api.MethodEventsSubscribe, params, func(raw json.RawMessage) error {
							var ev api.Event
							if err := json.Unmarshal(raw, &ev); err != nil {
								return err
							}
							switch ev.Type {
							case api.EventSubscribed:
								if first {
									first = false
									ready <- struct{}{}
								} else {
									select { // anything may have happened while it was down
									case wake <- struct{}{}:
									default:
									}
								}
							case api.EventTimelineEntry, api.EventReviewUpdated, api.EventPhaseChanged, api.EventPhaseRequested, api.EventAgentRecord:
								if ev.Type == api.EventTimelineEntry {
									var d api.TimelineEntryData
									if json.Unmarshal(ev.Data, &d) == nil && d.Seq > seen[ev.Ticket] {
										seen[ev.Ticket] = d.Seq
									}
								}
								// A timeline entry can come a moment before the state change it
								// records (a round closes, then the status becomes fixing), and a
								// failed timeline write makes none; the events published after the
								// state is written wake the wait too. One wake-up already waiting
								// is enough: the look reads everything.
								select {
								case wake <- struct{}{}:
								default:
								}
							}
							return nil
						})
						if ctx.Err() != nil {
							return
						}
						if first {
							failed <- err // never became live
							return
						}
						var apiErr *api.Error
						if errors.As(err, &apiErr) && (apiErr.Code == api.CodeNotFound || apiErr.Code == api.CodeInvalid) {
							failed <- err // the daemon is there and refuses: waiting will not mend it
							return
						}
						// The daemon may have restarted: rest, then a new connection (retried with
						// backoff while the daemon is away) and a subscription from where it was.
						c.Close() // c stays the closed one if the connect fails; Close twice is harmless
						next, cerr := v.redial(ctx, true)
						if cerr != nil {
							if ctx.Err() == nil {
								failed <- cerr
							}
							return
						}
						c = next
					}
				}(v)
			}
			for range vessels {
				select {
				case <-ready:
				case err := <-failed:
					return err
				case <-ctx.Done():
					return ended(ctx.Err())
				}
			}
			for {
				var res waitResult
				for _, tg := range targets {
					var t api.TicketGetResult
					if err := tg.v.call(ctx, api.MethodTicketGet, api.TicketGetParams{ID: tg.id}, &t); err != nil {
						return ended(err)
					}
					res = waitResult{Ticket: tg.label, Summary: t.Summary}
					s := t.Summary
					switch {
					case request && s.PhaseRequest != nil && (!fresh || !s.PhaseRequest.At.Before(since)):
						res.Matched = "phase_request"
					case question && s.Question != nil && (!fresh || !s.Question.At.Before(since)):
						res.Matched = "question"
					case slices.Contains(phases, string(s.Phase)):
						res.Matched = "phase"
					case s.Review != nil && slices.Contains(reviews, string(s.Review.Status)) && (!fresh || !s.Review.At.Before(since)):
						res.Matched = "review"
					}
					for _, kind := range kinds {
						if res.Matched != "" {
							break
						}
						var j api.JournalListResult
						if err := tg.v.call(ctx, api.MethodJournalList, api.JournalListParams{Ticket: tg.id, Kind: kind}, &j); err != nil {
							return ended(err)
						}
						for i := range j.Records {
							if !j.Records[i].At.Before(since) {
								res.Matched, res.Record = "record", &j.Records[i]
								break
							}
						}
					}
					if res.Matched != "" {
						break
					}
				}
				s := res.Summary
				if res.Matched != "" {
					if a.json {
						return printJSON(cmd.OutOrStdout(), res)
					}
					out := cmd.OutOrStdout()
					if len(targets) > 1 {
						fmt.Fprintf(out, "%s: ", res.Ticket)
					}
					switch res.Matched {
					case "record":
						fmt.Fprintf(out, "%s %s from %s: %s\n", res.Record.At.Local().Format("15:04:05"), res.Record.Kind, res.Record.Service, res.Record.Text)
					case "phase_request":
						fmt.Fprintf(out, "%s asks for %s: %s\n", s.PhaseRequest.Service, s.PhaseRequest.To, s.PhaseRequest.Reason)
					case "question":
						fmt.Fprintf(out, "%s asks: %s\n", s.Question.Service, s.Question.Text)
					case "phase":
						fmt.Fprintf(out, "phase is %s\n", s.Phase)
					case "review":
						fmt.Fprintf(out, "review %s, round %d\n", s.Review.Status, s.Review.Round)
					}
					return nil
				}
				select {
				case <-cmd.Context().Done():
					return cmd.Context().Err()
				case <-timedOut:
					return fmt.Errorf("timed out after %s", timeout)
				case err := <-failed:
					return err
				case <-wake: // something happened to a watched ticket: look again
				}
			}
		},
	}
	f := cmd.Flags()
	f.StringSliceVar(&kinds, "record", nil, "a journal record of this kind (several: any of them)")
	f.BoolVar(&question, "question", false, "an agent's open question to a person")
	f.BoolVar(&request, "phase-request", false, "an agent's request to move the ticket")
	f.BoolVar(&fresh, "new", false, "with --phase-request, --question or --review: only one made after the wait starts")
	f.StringSliceVar(&phases, "phase", nil, "the ticket being in this phase (several: any of them)")
	f.StringSliceVar(&reviews, "review", nil, "the review loop reaching this status (several: any of them)")
	f.DurationVar(&timeout, "timeout", 30*time.Minute, "how long to wait")
	return cmd
}
