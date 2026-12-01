package domain

import (
	"fmt"
	"slices"
	"strings"
)

type Phase string

const (
	PhasePlan      Phase = "plan"
	PhaseImplement Phase = "implement"
	PhaseTest      Phase = "test"
	PhaseReview    Phase = "review"
	PhasePush      Phase = "push"
	PhaseDone      Phase = "done"
)

var phases = []Phase{PhasePlan, PhaseImplement, PhaseTest, PhaseReview, PhasePush, PhaseDone}

func (p Phase) Valid() bool                   { return slices.Contains(phases, p) }
func (p Phase) MarshalText() ([]byte, error)  { return marshalEnum("phase", p, p.Valid()) }
func (p *Phase) UnmarshalText(b []byte) error { return unmarshalEnum("phase", phases, b, p) }

type ServiceStatus string

const (
	ServicePending     ServiceStatus = "pending"
	ServiceProvisioned ServiceStatus = "provisioned"
	ServiceRunning     ServiceStatus = "running"
	ServiceStopped     ServiceStatus = "stopped"
	ServiceError       ServiceStatus = "error"
)

var serviceStatuses = []ServiceStatus{ServicePending, ServiceProvisioned, ServiceRunning, ServiceStopped, ServiceError}

func (s ServiceStatus) Valid() bool { return slices.Contains(serviceStatuses, s) }
func (s ServiceStatus) MarshalText() ([]byte, error) {
	return marshalEnum("service status", s, s.Valid())
}
func (s *ServiceStatus) UnmarshalText(b []byte) error {
	return unmarshalEnum("service status", serviceStatuses, b, s)
}

type AgentState string

const (
	AgentWorking AgentState = "working"
	AgentBlocked AgentState = "blocked"
	AgentIdle    AgentState = "idle"
	AgentUnknown AgentState = "unknown"
	AgentExited  AgentState = "exited"
)

// ReviewStatus is where a ticket's review loop stands (docs/formats.md §5).
type ReviewStatus string

const (
	ReviewReviewing ReviewStatus = "reviewing" // a round is running: the reviewer has the code
	ReviewFixing    ReviewStatus = "fixing"    // the coder has the findings
	ReviewPassed    ReviewStatus = "passed"    // nothing blocking or should-fix is left
	ReviewStopped   ReviewStatus = "stopped"   // a cap, a dispute or a person stopped it
	// ReviewAwaitingReady: no round is running and none has a commit; the next
	// review.ready or `rig reviewer --start` starts one on the branch tip.
	ReviewAwaitingReady ReviewStatus = "awaiting_ready"
)

// Valid says whether s is one of the review statuses.
func (s ReviewStatus) Valid() bool {
	return slices.Contains([]ReviewStatus{ReviewReviewing, ReviewFixing, ReviewPassed, ReviewStopped, ReviewAwaitingReady}, s)
}

var agentStates = []AgentState{AgentWorking, AgentBlocked, AgentIdle, AgentUnknown, AgentExited}

func (a AgentState) Valid() bool                  { return slices.Contains(agentStates, a) }
func (a AgentState) MarshalText() ([]byte, error) { return marshalEnum("agent state", a, a.Valid()) }
func (a *AgentState) UnmarshalText(b []byte) error {
	return unmarshalEnum("agent state", agentStates, b, a)
}

type PushStatus string

const (
	PushPending PushStatus = "pending"
	PushDone    PushStatus = "done"
	PushFailed  PushStatus = "failed"
)

var pushStatuses = []PushStatus{PushPending, PushDone, PushFailed}

func (s PushStatus) Valid() bool                  { return slices.Contains(pushStatuses, s) }
func (s PushStatus) MarshalText() ([]byte, error) { return marshalEnum("push status", s, s.Valid()) }
func (s *PushStatus) UnmarshalText(b []byte) error {
	return unmarshalEnum("push status", pushStatuses, b, s)
}

// RestartAgents says what rig does with agents that were lost (their container exited
// or their terminal went away) while their ticket was in use.
type RestartAgents string

const (
	RestartOff  RestartAgents = "off"
	RestartAsk  RestartAgents = "ask"
	RestartAuto RestartAgents = "auto"
)

var restartAgentsModes = []RestartAgents{RestartOff, RestartAsk, RestartAuto}

func (m RestartAgents) Valid() bool { return slices.Contains(restartAgentsModes, m) }
func (m RestartAgents) MarshalText() ([]byte, error) {
	return marshalEnum("restart_agents mode", m, m.Valid())
}
func (m *RestartAgents) UnmarshalText(b []byte) error {
	return unmarshalEnum("restart_agents mode", restartAgentsModes, b, m)
}

type PushMode string

const (
	PushNone   PushMode = "none"
	PushBranch PushMode = "push-branch"
	PushPR     PushMode = "pr"
	PushMerge  PushMode = "merge"
)

var pushModes = []PushMode{PushNone, PushBranch, PushPR, PushMerge}

func (m PushMode) Valid() bool                   { return slices.Contains(pushModes, m) }
func (m PushMode) MarshalText() ([]byte, error)  { return marshalEnum("push mode", m, m.Valid()) }
func (m *PushMode) UnmarshalText(b []byte) error { return unmarshalEnum("push mode", pushModes, b, m) }

type Sandbox string

const (
	SandboxContainer Sandbox = "container"
	SandboxHost      Sandbox = "host"
)

var sandboxes = []Sandbox{SandboxContainer, SandboxHost}

func (s Sandbox) Valid() bool                   { return slices.Contains(sandboxes, s) }
func (s Sandbox) MarshalText() ([]byte, error)  { return marshalEnum("sandbox", s, s.Valid()) }
func (s *Sandbox) UnmarshalText(b []byte) error { return unmarshalEnum("sandbox", sandboxes, b, s) }

type NetworkMode string

const (
	NetworkBridge   NetworkMode = "bridge"
	NetworkInternal NetworkMode = "internal"
)

var networkModes = []NetworkMode{NetworkBridge, NetworkInternal}

func (n NetworkMode) Valid() bool { return slices.Contains(networkModes, n) }
func (n NetworkMode) MarshalText() ([]byte, error) {
	return marshalEnum("network mode", n, n.Valid())
}
func (n *NetworkMode) UnmarshalText(b []byte) error {
	return unmarshalEnum("network mode", networkModes, b, n)
}

type AuthType string

const (
	AuthHostLogin  AuthType = "host_login"
	AuthOAuthToken AuthType = "oauth_token"
	AuthAPIKey     AuthType = "api_key"
	AuthAuthToken  AuthType = "auth_token"
	AuthBedrock    AuthType = "bedrock"
	AuthVertex     AuthType = "vertex"
	AuthFoundry    AuthType = "foundry"
)

var authTypes = []AuthType{AuthHostLogin, AuthOAuthToken, AuthAPIKey, AuthAuthToken, AuthBedrock, AuthVertex, AuthFoundry}

func (a AuthType) Valid() bool                   { return slices.Contains(authTypes, a) }
func (a AuthType) MarshalText() ([]byte, error)  { return marshalEnum("auth type", a, a.Valid()) }
func (a *AuthType) UnmarshalText(b []byte) error { return unmarshalEnum("auth type", authTypes, b, a) }

type CheckoutKind string

const (
	CheckoutClone    CheckoutKind = "clone"
	CheckoutWorktree CheckoutKind = "worktree"
)

var checkoutKinds = []CheckoutKind{CheckoutClone, CheckoutWorktree}

func (k CheckoutKind) Valid() bool { return slices.Contains(checkoutKinds, k) }
func (k CheckoutKind) MarshalText() ([]byte, error) {
	return marshalEnum("checkout kind", k, k.Valid())
}
func (k *CheckoutKind) UnmarshalText(b []byte) error {
	return unmarshalEnum("checkout kind", checkoutKinds, b, k)
}

type Gate string

const (
	GatePlanApproval      Gate = "plan_approval"
	GateReviewApproval    Gate = "review_approval"
	GateManualTestSignoff Gate = "manual_test_signoff"
)

var gates = []Gate{GatePlanApproval, GateReviewApproval, GateManualTestSignoff}

func (g Gate) Valid() bool                   { return slices.Contains(gates, g) }
func (g Gate) MarshalText() ([]byte, error)  { return marshalEnum("gate", g, g.Valid()) }
func (g *Gate) UnmarshalText(b []byte) error { return unmarshalEnum("gate", gates, b, g) }

func marshalEnum[T ~string](kind string, v T, valid bool) ([]byte, error) {
	if !valid {
		return nil, fmt.Errorf("invalid %s %q", kind, string(v))
	}
	return []byte(v), nil
}

func unmarshalEnum[T ~string](kind string, valid []T, text []byte, out *T) error {
	v := T(text)
	if !slices.Contains(valid, v) {
		names := make([]string, len(valid))
		for i, n := range valid {
			names[i] = string(n)
		}
		return fmt.Errorf("invalid %s %q (want one of: %s)", kind, text, strings.Join(names, ", "))
	}
	*out = v
	return nil
}
