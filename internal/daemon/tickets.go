package daemon

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/events"
	"github.com/charlesrobsampson/rig/internal/lifecycle"
	"github.com/charlesrobsampson/rig/internal/reconcile"
	"github.com/charlesrobsampson/rig/internal/registry"
)

// RegisterTicketHandlers serves ticket.list, ticket.rescan and ticket.get from the
// registry. The registry reads the ticket files on every call, so rescan is the same
// fresh read as list; it exists so clients can ask for one explicitly.
func RegisterTicketHandlers(s *Server, r *registry.Registry) {
	list := func(context.Context, json.RawMessage) (any, error) {
		tickets, err := r.List()
		if err != nil {
			return nil, err
		}
		return api.TicketListResult{Tickets: tickets}, nil
	}
	s.Handle(api.MethodTicketList, list)
	s.Handle(api.MethodTicketRescan, list)

	s.Handle(api.MethodTicketGet, func(_ context.Context, params json.RawMessage) (any, error) {
		var p api.TicketGetParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "ticket.get needs params like {\"id\": \"ticket-1\"}"}
		}
		if err := domain.ValidateTicketID(p.ID); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: err.Error()}
		}
		res, err := r.Get(p.ID)
		if errors.Is(err, registry.ErrNotFound) {
			return nil, &api.Error{Code: api.CodeNotFound, Message: err.Error()}
		}
		return res, err
	})

	s.Handle(api.MethodTicketFile, func(_ context.Context, params json.RawMessage) (any, error) {
		var p api.TicketFileParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "ticket.file needs params like {\"ticket\": \"ticket-1\", \"name\": \"plan.md\"}"}
		}
		content, err := r.File(p.Ticket, p.Name)
		switch {
		case errors.Is(err, registry.ErrNotFound):
			return nil, &api.Error{Code: api.CodeNotFound, Message: err.Error()}
		case errors.Is(err, registry.ErrBadFile):
			return nil, &api.Error{Code: api.CodeInvalid, Message: err.Error()}
		case err != nil:
			if domain.ValidateTicketID(p.Ticket) != nil {
				return nil, &api.Error{Code: api.CodeInvalid, Message: err.Error()}
			}
			return nil, err
		}
		return api.TicketFileResult{Name: p.Name, Content: content}, nil
	})
}

// RegisterReconcileHandler serves reconcile.run: compare state.json with reality, and
// with fix remove orphaned rig containers and networks. It never changes state.json.
func RegisterReconcileHandler(s *Server, r *reconcile.Reconciler) {
	s.Handle(api.MethodReconcileRun, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.ReconcileParams
		if len(params) > 0 && string(params) != "null" {
			if err := json.Unmarshal(params, &p); err != nil {
				return nil, &api.Error{Code: api.CodeInvalid, Message: "reconcile.run needs params like {\"fix\": false}"}
			}
		}
		return r.Reconcile(ctx, p.Fix)
	})
}

// RegisterTicketCreateHandler serves ticket.new: create the ticket's files, then
// announce it on the bus. Nothing is announced for a failed create.
func RegisterTicketCreateHandler(s *Server, c *registry.Creator, bus *events.Bus) {
	s.Handle(api.MethodTicketNew, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.TicketNewParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "ticket.new needs params like {\"id\": \"...\", \"title\": \"...\", \"services\": [...]}"}
		}
		res, err := c.Create(ctx, p)
		if err != nil {
			return nil, err
		}
		if err := bus.Publish(api.EventTicketCreated, res.Summary.ID, "", api.EmptyData{}); err != nil {
			return nil, err
		}
		return res, nil
	})
}

// RegisterLifecycleHandlers serves ticket.start, ticket.stop, gate.list, gate.approve,
// phase.set and transition.request. gate.approve and phase.set are human actions and
// must never be exposed to agents; transition.request is the agents' way to ask.
func RegisterLifecycleHandlers(s *Server, m *lifecycle.Manager) {
	s.Handle(api.MethodTicketStart, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.TicketStartParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "ticket.start needs params like {\"id\": \"ticket-1\"}"}
		}
		return m.Start(ctx, p)
	})
	registerStop(s, m)
	s.Handle(api.MethodTicketCloseout, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.CloseoutParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "ticket.closeout needs params like {\"id\": \"ticket-1\"} or {\"all_done\": true}"}
		}
		return m.Closeout(ctx, p)
	})
	s.Handle(api.MethodDaemonGC, func(ctx context.Context, _ json.RawMessage) (any, error) {
		return m.GC(ctx), nil
	})
	s.Handle(api.MethodDaemonBusy, func(context.Context, json.RawMessage) (any, error) {
		return api.DaemonBusyResult{Tickets: m.InFlight()}, nil
	})
	s.Handle(api.MethodTicketSync, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.SyncParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "ticket.sync needs params like {\"id\": \"ticket-1\"}"}
		}
		return m.Sync(ctx, p)
	})
	s.Handle(api.MethodTicketStats, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.StatsParams
		if len(params) > 0 && string(params) != "null" {
			if err := json.Unmarshal(params, &p); err != nil {
				return nil, &api.Error{Code: api.CodeInvalid, Message: "ticket.stats needs params like {\"ids\": [\"ticket-1\"]} (or none for every ticket)"}
			}
		}
		return m.Stats(ctx, p)
	})
	s.Handle(api.MethodReviewerStatus, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.ReviewerParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "reviewer.status needs params like {\"ticket\": \"ticket-1\"}"}
		}
		return m.ReviewerStatus(ctx, p)
	})
	s.Handle(api.MethodReviewerStart, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.ReviewerParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "reviewer.start needs params like {\"ticket\": \"ticket-1\"}"}
		}
		return m.ReviewerStart(ctx, p)
	})
	s.Handle(api.MethodReviewerDecide, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.ReviewerDecideParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "reviewer.decide needs params like {\"ticket\": \"ticket-1\", \"outcome\": \"pass\", \"reason\": \"...\"}"}
		}
		return m.ReviewerDecide(ctx, p)
	})
	s.Handle(api.MethodTestsRender, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.TestsRenderParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "tests.render needs params like {\"ticket\": \"ticket-1\"}"}
		}
		return m.RenderTests(ctx, p)
	})
	s.Handle(api.MethodTestsStep, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.TestsStepParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "tests.step needs params like {\"ticket\": \"ticket-1\", \"step\": \"login\", \"done\": true}"}
		}
		return m.TestsStep(ctx, p)
	})
	s.Handle(api.MethodTestsSignoff, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.TestsSignoffParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "tests.signoff needs params like {\"ticket\": \"ticket-1\"}"}
		}
		return m.TestsSignoff(ctx, p)
	})
	s.Handle(api.MethodPushRun, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.PushRunParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "push.run needs params like {\"id\": \"ticket-1\"}"}
		}
		return m.Push(ctx, p)
	})
	s.Handle(api.MethodContractList, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.ContractListParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "contract.list needs params like {\"ticket\": \"ticket-1\"}"}
		}
		return m.ContractList(ctx, p)
	})
	s.Handle(api.MethodContractAccept, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.ContractResolveParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "contract.accept needs params like {\"ticket\": \"ticket-1\", \"proposal\": \"P-api-1\"}"}
		}
		return m.ContractAccept(ctx, p)
	})
	s.Handle(api.MethodContractReject, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.ContractResolveParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "contract.reject needs params like {\"ticket\": \"ticket-1\", \"proposal\": \"P-api-1\", \"reason\": \"...\"}"}
		}
		return m.ContractReject(ctx, p)
	})
	s.Handle(api.MethodContractPropose, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.ContractProposeParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "contract.propose needs params like {\"ticket\": \"ticket-1\", \"service\": \"api\", \"what\": \"...\", \"why\": \"...\"}"}
		}
		return m.ContractPropose(ctx, p)
	})
	s.Handle(api.MethodContractAck, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.ContractAckParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "contract.ack needs params like {\"ticket\": \"ticket-1\"}"}
		}
		return struct{}{}, m.ContractAck(ctx, p)
	})
	s.Handle(api.MethodReviewDiff, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.ReviewDiffParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "review.diff needs params like {\"ticket\": \"ticket-1\"}"}
		}
		return m.ReviewDiff(ctx, p)
	})
	s.HandleStream(api.MethodLogsStream, func(ctx context.Context, params json.RawMessage, send func(any) error) error {
		var p api.LogsParams
		if err := json.Unmarshal(params, &p); err != nil {
			return &api.Error{Code: api.CodeInvalid, Message: "logs.stream needs params like {\"ticket\": \"ticket-1\", \"follow\": true}"}
		}
		return m.StreamLogs(ctx, p, send)
	})
	s.Handle(api.MethodAgentAttach, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.AgentAttachParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "agent.attach needs params like {\"ticket\": \"ticket-1\", \"service\": \"api\"}"}
		}
		return m.Attach(ctx, p)
	})
	s.Handle(api.MethodGateList, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.GateListParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "gate.list needs params like {\"id\": \"ticket-1\"}"}
		}
		return m.Gates(ctx, p)
	})
	s.Handle(api.MethodGateApprove, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.GateApproveParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "gate.approve needs params like {\"id\": \"ticket-1\", \"gate\": \"plan_approval\"}"}
		}
		return m.Approve(ctx, p)
	})
	s.Handle(api.MethodPhaseSet, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.PhaseSetParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "phase.set needs params like {\"id\": \"ticket-1\", \"to\": \"implement\"}"}
		}
		return m.SetPhase(ctx, p)
	})
	s.Handle(api.MethodTicketRework, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.ReworkParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "ticket.rework needs params like {\"id\": \"ticket-1\", \"finding\": \"...\", \"lens\": \"security\"}"}
		}
		return m.Rework(ctx, p)
	})
	s.Handle(api.MethodTransitionRequest, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.TransitionRequestParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "transition.request needs params like {\"id\": \"ticket-1\", \"service\": \"api\", \"to\": \"test\"}"}
		}
		return m.RequestTransition(ctx, p)
	})
}

func registerStop(s *Server, m *lifecycle.Manager) {
	s.Handle(api.MethodTicketStop, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.TicketStopParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "ticket.stop needs params like {\"id\": \"ticket-1\"}"}
		}
		return m.Stop(ctx, p)
	})
}

// RegisterRestartHandler serves agent.restart: relaunch lost agents. It looks first
// (a reconcile pass), so an agent lost a moment ago is found without waiting for the
// next pass.
func RegisterRestartHandler(s *Server, m *lifecycle.Manager, r *reconcile.Reconciler) {
	s.Handle(api.MethodAgentRestart, func(ctx context.Context, params json.RawMessage) (any, error) {
		var p api.AgentRestartParams
		if err := json.Unmarshal(params, &p); err != nil {
			return nil, &api.Error{Code: api.CodeInvalid, Message: "agent.restart needs params like {\"ticket\": \"ticket-1\"} or {\"all\": true}"}
		}
		if _, err := r.Reconcile(ctx, false); err != nil {
			return nil, err
		}
		return m.RestartAgents(ctx, p)
	})
}
