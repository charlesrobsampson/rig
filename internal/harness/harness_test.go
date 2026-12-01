package harness_test

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/charlesrobsampson/rig/internal/config"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/harness"
)

func ticketDir(t *testing.T, files map[string]string) string {
	t.Helper()
	dir := t.TempDir()
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func ticket(services ...string) domain.Ticket {
	t := domain.Ticket{ID: "demo-1", Title: "Add locale"}
	for _, s := range services {
		t.Services = append(t.Services, domain.Service{Name: s})
	}
	return t
}

func promptOf(l harness.Launch) string { return l.Command[len(l.Command)-1] }

func launch(t *testing.T, r harness.Request) harness.Launch {
	t.Helper()
	h, err := harness.Get("claude-code")
	if err != nil {
		t.Fatal(err)
	}
	l, err := h.Command(r)
	if err != nil {
		t.Fatal(err)
	}
	return l
}

var artifacts = map[string]string{"plan.md": "# Plan\nUse a locale header.\n", "tasks.md": "- [ ] add header\n", "contract.md": "# Contract\n## Agreed\nGET /x\n"}

func TestTheLaunchCommandPerPhase(t *testing.T) {
	dir := ticketDir(t, artifacts)
	for _, phase := range []domain.Phase{domain.PhasePlan, domain.PhaseImplement, domain.PhaseTest, domain.PhaseReview, domain.PhasePush} {
		t.Run(string(phase), func(t *testing.T) {
			l := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: phase, TicketDir: dir, Dir: "/work/api"})
			// --add-dir takes several values, so the prompt must follow "--" or Claude Code
			// reads it as another directory and the agent starts with no instructions.
			if l.Command[0] != "claude" || l.Command[1] != "--settings" || l.Command[3] != "--add-dir" || l.Command[4] != dir || l.Command[5] != "--" || len(l.Command) != 7 {
				t.Fatalf("command = %q, want claude --settings <json> --add-dir <ticket dir> -- <prompt>", l.Command[:6])
			}
			if l.Dir != "/work/api" {
				t.Errorf("dir = %q", l.Dir)
			}
			prompt := promptOf(l)
			if !strings.Contains(prompt, "Current phase: "+string(phase)+".") {
				t.Errorf("prompt does not name the phase %s:\n%s", phase, prompt)
			}
			if !strings.Contains(prompt, "## This phase ("+string(phase)+")") {
				t.Errorf("prompt has no rules for %s", phase)
			}
		})
	}
	t.Run("done has no phase rules but still launches", func(t *testing.T) {
		l := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhaseDone, TicketDir: dir, Dir: "/w"})
		if strings.Contains(promptOf(l), "## This phase") {
			t.Error("a done ticket got phase rules")
		}
	})
}

func TestThePromptCarriesTheArtifactsAndTheRules(t *testing.T) {
	dir := ticketDir(t, artifacts)
	l := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhaseImplement, TicketDir: dir, Dir: "/w"})
	prompt := promptOf(l)
	for _, want := range []string{
		`service "api" of rig ticket demo-1: Add locale`,
		"Use a locale header.", "- [ ] add header",
		"Never edit state.json or ticket.yaml", "Request phase transitions", "manual-tests.md",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt is missing %q", want)
		}
	}
}

func TestTheContractIsIncludedOnlyForMultiServiceTickets(t *testing.T) {
	dir := ticketDir(t, artifacts)
	single := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhaseImplement, TicketDir: dir, Dir: "/w"})
	if strings.Contains(promptOf(single), "GET /x") {
		t.Error("a single-service prompt included contract.md")
	}
	multi := launch(t, harness.Request{Ticket: ticket("api", "web"), Service: "web", Phase: domain.PhaseImplement, TicketDir: dir, Dir: "/w"})
	if !strings.Contains(promptOf(multi), "GET /x") {
		t.Error("a multi-service prompt left out contract.md")
	}
}

func TestContractRulesAppearOnlyForMultiServiceTickets(t *testing.T) {
	dir := ticketDir(t, artifacts)
	rules := []string{"Read contract.md", "Never edit the \"## Agreed\" section", "## Proposed changes", "a human accepts or rejects it", "rejected"}
	single := promptOf(launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhaseImplement, TicketDir: dir, Dir: "/w"}))
	for _, r := range rules {
		if strings.Contains(single, r) {
			t.Errorf("a single-service prompt mentions %q; it has no contract", r)
		}
	}
	for _, phase := range []domain.Phase{domain.PhasePlan, domain.PhaseImplement} {
		multi := promptOf(launch(t, harness.Request{Ticket: ticket("api", "web"), Service: "web", Phase: phase, TicketDir: dir, Dir: "/w"}))
		for _, r := range rules {
			if !strings.Contains(multi, r) {
				t.Errorf("phase %s: a multi-service prompt lacks %q", phase, r)
			}
		}
	}
}

func TestMissingArtifactsAreSkippedNotFatal(t *testing.T) {
	l := launch(t, harness.Request{Ticket: ticket("api", "web"), Service: "api", Phase: domain.PhasePlan, TicketDir: ticketDir(t, map[string]string{"plan.md": "only a plan"}), Dir: "/w"})
	if !strings.Contains(promptOf(l), "only a plan") || strings.Contains(promptOf(l), "## tasks.md") {
		t.Errorf("prompt = %s", promptOf(l))
	}
}

func TestTheHooksReportStateThroughRigAgentEvent(t *testing.T) {
	l := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhasePlan, TicketDir: ticketDir(t, artifacts), Dir: "/w"})
	var s struct {
		Hooks map[string][]struct {
			Matcher string `json:"matcher"`
			Hooks   []struct{ Type, Command string }
		}
	}
	if err := json.Unmarshal([]byte(l.Command[2]), &s); err != nil {
		t.Fatalf("--settings is not JSON: %v", err)
	}
	want := map[string]string{
		"SessionStart": "ready", "UserPromptSubmit": "working", "PreToolUse": "working",
		"PermissionRequest": "blocked", "Stop": "idle", "SessionEnd": "exited",
	}
	got := map[string]string{}
	for event, groups := range s.Hooks {
		if len(groups) != 1 || len(groups[0].Hooks) != 1 || groups[0].Hooks[0].Type != "command" {
			t.Fatalf("%s hook shape = %+v", event, groups)
		}
		got[event] = strings.TrimPrefix(groups[0].Hooks[0].Command, "rig agent-event ")
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("hooks = %v, want %v", got, want)
	}

	custom := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhasePlan, TicketDir: ticketDir(t, artifacts), Dir: "/w", HookCommand: "/opt/rig agent-event"})
	if !strings.Contains(custom.Command[2], `"/opt/rig agent-event idle"`) {
		t.Errorf("a custom hook command was ignored: %s", custom.Command[2])
	}
}

func TestEnvironment(t *testing.T) {
	dir := ticketDir(t, artifacts)
	tk := ticket("api")
	tk.Env = map[string]string{"LOG_LEVEL": "debug", "RIG_TICKET": "evil"}
	tk.Secrets = []string{"DB_PASSWORD"}
	base := harness.Request{Ticket: tk, Service: "api", Phase: domain.PhasePlan, TicketDir: dir, Dir: "/w",
		Secrets: map[string]string{"DB_PASSWORD": "hunter2", "UNRELATED_TOKEN": "leak-me", "ANTHROPIC_API_KEY": "sk-not-listed"}}

	t.Run("bridge network", func(t *testing.T) {
		r := base
		r.Network = domain.NetworkBridge
		want := map[string]string{"RIG_TICKET": "demo-1", "RIG_SERVICE": "api", "LOG_LEVEL": "debug", "DB_PASSWORD": "hunter2"}
		if got := launch(t, r).Env; !reflect.DeepEqual(got, want) {
			t.Errorf("env = %v, want %v (a ticket cannot override RIG_TICKET; unlisted secrets stay out)", got, want)
		}
	})
	t.Run("internal network disables update checks and telemetry", func(t *testing.T) {
		r := base
		r.Network = domain.NetworkInternal
		env := launch(t, r).Env
		for _, k := range []string{"DISABLE_AUTOUPDATER", "DISABLE_TELEMETRY", "DISABLE_ERROR_REPORTING"} {
			if env[k] != "1" {
				t.Errorf("%s = %q, want 1", k, env[k])
			}
		}
		if _, ok := env["UNRELATED_TOKEN"]; ok {
			t.Error("an unlisted secret reached the environment")
		}
	})
	t.Run("a listed secret with no value is an error naming it, not its value", func(t *testing.T) {
		r := base
		r.Secrets = nil
		h, _ := harness.Get("")
		_, err := h.Command(r)
		if err == nil || !strings.Contains(err.Error(), "DB_PASSWORD") {
			t.Errorf("error = %v", err)
		}
	})
}

func TestSecretValuesNeverAppearInThePromptOrCommand(t *testing.T) {
	dir := ticketDir(t, artifacts)
	tk := ticket("api")
	tk.Secrets = []string{"DB_PASSWORD"}
	l := launch(t, harness.Request{Ticket: tk, Service: "api", Phase: domain.PhaseImplement, TicketDir: dir, Dir: "/w",
		Secrets: map[string]string{"DB_PASSWORD": "hunter2-sentinel", "KEY": "sk-sentinel"},
		Profile: &config.AuthProfile{Type: domain.AuthAPIKey, Secrets: []string{"KEY"}}})
	for _, arg := range l.Command {
		if strings.Contains(arg, "hunter2-sentinel") || strings.Contains(arg, "sk-sentinel") {
			t.Errorf("a secret value appears in the command line: %.80s", arg)
		}
	}
}

func TestAuthProfilesMapToTheVariablesClaudeCodeReads(t *testing.T) {
	secrets := map[string]string{"TOKEN": "t0k", "AWS_ACCESS_KEY_ID": "akid", "AWS_SECRET_ACCESS_KEY": "shh", "OTHER": "no"}
	tests := []struct {
		name    string
		profile config.AuthProfile
		want    map[string]string
		wantErr string
	}{
		{"host login passes nothing", config.AuthProfile{Type: domain.AuthHostLogin}, map[string]string{}, ""},
		{"oauth token", config.AuthProfile{Type: domain.AuthOAuthToken, Secrets: []string{"TOKEN"}}, map[string]string{"CLAUDE_CODE_OAUTH_TOKEN": "t0k"}, ""},
		{"api key", config.AuthProfile{Type: domain.AuthAPIKey, Secrets: []string{"TOKEN"}}, map[string]string{"ANTHROPIC_API_KEY": "t0k"}, ""},
		{"auth token with a gateway url", config.AuthProfile{Type: domain.AuthAuthToken, Secrets: []string{"TOKEN"}, Env: map[string]string{"ANTHROPIC_BASE_URL": "https://gw.example"}},
			map[string]string{"ANTHROPIC_AUTH_TOKEN": "t0k", "ANTHROPIC_BASE_URL": "https://gw.example"}, ""},
		{"bedrock keeps each secret's own name", config.AuthProfile{Type: domain.AuthBedrock, Secrets: []string{"AWS_ACCESS_KEY_ID", "AWS_SECRET_ACCESS_KEY"}, Env: map[string]string{"AWS_REGION": "us-east-1"}},
			map[string]string{"CLAUDE_CODE_USE_BEDROCK": "1", "AWS_ACCESS_KEY_ID": "akid", "AWS_SECRET_ACCESS_KEY": "shh", "AWS_REGION": "us-east-1"}, ""},
		{"vertex", config.AuthProfile{Type: domain.AuthVertex, Env: map[string]string{"CLOUD_ML_REGION": "us-east5"}},
			map[string]string{"CLAUDE_CODE_USE_VERTEX": "1", "CLOUD_ML_REGION": "us-east5"}, ""},
		{"foundry", config.AuthProfile{Type: domain.AuthFoundry}, map[string]string{"CLAUDE_CODE_USE_FOUNDRY": "1"}, ""},
		{"a missing secret value", config.AuthProfile{Type: domain.AuthAPIKey, Secrets: []string{"MISSING"}}, nil, `"MISSING"`},
		{"two secrets for a single-token type", config.AuthProfile{Type: domain.AuthOAuthToken, Secrets: []string{"TOKEN", "OTHER"}}, nil, "exactly one secret"},
		{"no secret for a single-token type", config.AuthProfile{Type: domain.AuthOAuthToken}, nil, "exactly one secret"},
		{"an unknown type", config.AuthProfile{Type: "magic"}, nil, "unknown auth type"},
	}
	h, _ := harness.Get("claude-code")
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := h.AuthEnv(tt.profile, secrets)
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Errorf("error = %v, want %q", err, tt.wantErr)
				}
				return
			}
			if err != nil || !reflect.DeepEqual(got, tt.want) {
				t.Errorf("AuthEnv = %v, %v; want %v", got, err, tt.want)
			}
		})
	}
}

func TestAuthEnvReachesTheLaunchEnvironment(t *testing.T) {
	l := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhasePlan, TicketDir: ticketDir(t, artifacts), Dir: "/w",
		Profile: &config.AuthProfile{Type: domain.AuthOAuthToken, Secrets: []string{"TOKEN"}}, Secrets: map[string]string{"TOKEN": "t0k"}})
	if l.Env["CLAUDE_CODE_OAUTH_TOKEN"] != "t0k" {
		t.Errorf("env = %v", l.Env)
	}
}

func TestUnknownHarnessesAndBadRequests(t *testing.T) {
	if _, err := harness.Get("cursor"); err == nil || !strings.Contains(err.Error(), "cursor") || !strings.Contains(err.Error(), "claude-code") {
		t.Errorf("Get(cursor) = %v, want an error naming it and the supported harness", err)
	}
	for _, name := range []string{"", "claude-code"} {
		if h, err := harness.Get(name); err != nil || h.Name() != "claude-code" {
			t.Errorf("Get(%q) = %v, %v", name, h, err)
		}
	}
	h, _ := harness.Get("")
	for name, r := range map[string]harness.Request{
		"no service":      {Ticket: ticket("api"), Dir: "/w"},
		"no directory":    {Ticket: ticket("api"), Service: "api"},
		"unknown service": {Ticket: ticket("api"), Service: "web", Dir: "/w"},
	} {
		if _, err := h.Command(r); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestWithoutATicketDirectoryNoExtraDirectoryIsGranted(t *testing.T) {
	l := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhasePlan, Dir: "/w"})
	for _, arg := range l.Command {
		if arg == "--add-dir" {
			t.Errorf("command = %q", l.Command[:3])
		}
	}
}

func TestAnAgentThatSeesTheTicketFilesElsewhereGetsThatPath(t *testing.T) {
	dir := ticketDir(t, artifacts)
	l := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhasePlan, TicketDir: dir, AgentTicketDir: "/rig/ticket", Dir: "/work"})
	if l.Command[3] != "--add-dir" || l.Command[4] != "/rig/ticket" {
		t.Errorf("command = %q, want --add-dir /rig/ticket", l.Command[:5])
	}
	if !strings.Contains(promptOf(l), "Use a locale header.") {
		t.Error("the prompt is still built from the files rig reads on the host")
	}
}

func TestTheManualTestsInstructionAppearsOnlyFromImplementOn(t *testing.T) {
	dir := ticketDir(t, artifacts)
	for _, phase := range []domain.Phase{domain.PhasePlan, domain.PhaseImplement, domain.PhaseTest, domain.PhaseReview, domain.PhasePush, domain.PhaseDone} {
		t.Run(string(phase), func(t *testing.T) {
			prompt := promptOf(launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: phase, TicketDir: dir, Dir: "/w"}))
			has := strings.Contains(prompt, "## manual-tests.md")
			want := phase != domain.PhasePlan
			if has != want {
				t.Errorf("manual-tests.md instruction present = %v, want %v for phase %s", has, want, phase)
			}
			if !want && strings.Contains(prompt, "manual-tests.md") {
				t.Errorf("the plan phase prompt mentions manual-tests.md:\n%s", prompt)
			}
		})
	}
}

func TestTheManualTestsInstructionTeachesTheFormatAndEveryPlaceholder(t *testing.T) {
	prompt := promptOf(launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhaseTest, TicketDir: ticketDir(t, artifacts), Dir: "/w"}))
	for _, want := range []string{
		"### <id>: <title>", "lowercase letters, digits and dashes", "Never write host addresses or ports",
		"{{<service>.url}}", "{{<service>.port}}", "{{<service>.internal_url}}", "{{<dependency>.host}}", "{{ticket.id}}",
		"an unknown one makes the whole file unreadable",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("the instruction lacks %q", want)
		}
	}
}

func TestTheStatusLineReportsCostOnlyWhenACostCommandIsGiven(t *testing.T) {
	dir := ticketDir(t, artifacts)
	without := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhaseImplement, TicketDir: dir, Dir: "/w"})
	var s struct {
		StatusLine *struct{ Type, Command string } `json:"statusLine"`
	}
	json.Unmarshal([]byte(without.Command[2]), &s)
	if s.StatusLine != nil {
		t.Errorf("a status line was configured with no cost command: %+v", s.StatusLine)
	}
	with := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhaseImplement, TicketDir: dir, Dir: "/w", CostCommand: "'/bin/rig' agent-event cost"})
	if err := json.Unmarshal([]byte(with.Command[2]), &s); err != nil || s.StatusLine == nil || s.StatusLine.Type != "command" || s.StatusLine.Command != "'/bin/rig' agent-event cost" {
		t.Errorf("status line = %+v, %v", s.StatusLine, err)
	}
	// the state hooks are still there
	var hooks struct{ Hooks map[string]any }
	json.Unmarshal([]byte(with.Command[2]), &hooks)
	if len(hooks.Hooks) != 6 {
		t.Errorf("hooks = %v", hooks.Hooks)
	}
}

func TestThePromptTeachesHowToJournalARecordWithTheHookCommand(t *testing.T) {
	host, err := harness.Prompt(harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhaseImplement, TicketDir: ticketDir(t, artifacts), Dir: "/w"})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Journal", `rig agent-event '{"kind":"feedback"`, `"kind": "feedback"`, "\\u0027"} {
		if !strings.Contains(host, want) {
			t.Errorf("prompt lacks %q:\n%s", want, host)
		}
	}

	container := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhasePlan, TicketDir: ticketDir(t, artifacts), Dir: "/w", HookCommand: `sh -c 'printf "%s\n" "$1" >> /rig-events/events.log' rig-event`})
	prompt := container.Command[len(container.Command)-1]
	if !strings.Contains(prompt, `sh -c 'printf "%s\n" "$1" >> /rig-events/events.log' rig-event '{"kind":"feedback"`) {
		t.Errorf("the prompt must name the command this agent's hooks use:\n%s", prompt)
	}
}

func TestTheRulesAllowTheTicketFilesAndSayWhereTheyAre(t *testing.T) {
	dir := ticketDir(t, artifacts)
	cases := []struct {
		name           string
		services       []string
		phase          domain.Phase
		agentTicketDir string
		want, not      []string
	}{
		{"plan, one service, container", []string{"api"}, domain.PhasePlan, "/rig/ticket", []string{"/rig/ticket", "plan.md", "tasks.md"}, []string{"manual-tests.md", "Proposed changes"}},
		{"implement, one service, host", []string{"api"}, domain.PhaseImplement, "", []string{dir, "plan.md", "tasks.md", "manual-tests.md"}, []string{"Proposed changes"}},
		{"plan, two services", []string{"api", "web"}, domain.PhasePlan, "/rig/ticket", []string{"plan.md", "tasks.md", "## Proposed changes"}, []string{"manual-tests.md"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			prompt := promptOf(launch(t, harness.Request{Ticket: ticket(c.services...), Service: "api", Phase: c.phase, TicketDir: dir, AgentTicketDir: c.agentTicketDir, Dir: "/w"}))
			rule := prompt[strings.Index(prompt, "- Edit only"):]
			rule = rule[:strings.Index(rule, "\n")]
			for _, want := range c.want {
				if !strings.Contains(rule, want) {
					t.Errorf("rule lacks %q: %s", want, rule)
				}
			}
			for _, not := range c.not {
				if strings.Contains(rule, not) {
					t.Errorf("rule mentions %q: %s", not, rule)
				}
			}
		})
	}
}

func TestThePromptSaysToCommitAndWhy(t *testing.T) {
	dir := ticketDir(t, artifacts)
	for _, phase := range []domain.Phase{domain.PhaseImplement, domain.PhaseTest, domain.PhaseReview} {
		prompt := promptOf(launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: phase, TicketDir: dir, Dir: "/w"}))
		for _, want := range []string{"Commit", "rig imports", "not reviewed or pushed"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("phase %s: prompt lacks %q", phase, want)
			}
		}
	}
	plan := promptOf(launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhasePlan, TicketDir: dir, Dir: "/w"}))
	if !strings.Contains(plan, "do not change your checkout") {
		t.Error("the plan phase must say the checkout stays as it is")
	}
}

func TestThePromptSaysHowToRequestAPhase(t *testing.T) {
	prompt := promptOf(launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhasePlan, TicketDir: ticketDir(t, artifacts), Dir: "/w", HookCommand: "rig agent-event"}))
	for _, want := range []string{`"transition.request"`, `{"to": "<phase>"`, "Request the implement phase"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("prompt lacks %q", want)
		}
	}
}

func TestAPhaseNoticeCarriesTheNewPhasesRules(t *testing.T) {
	r := harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhaseImplement, TicketDir: "/host/t", AgentTicketDir: "/rig/ticket"}
	notice := harness.PhaseNotice(r, domain.PhasePlan, "")
	for _, want := range []string{
		"from plan to implement", "Current phase: implement.", "## This phase (implement)",
		"Work through tasks.md", "Commit each change", "## manual-tests.md", "{{<service>.url}}",
		"/rig/ticket), plan.md, tasks.md, manual-tests.md and pr.md", `"transition.request"`,
	} {
		if !strings.Contains(notice, want) {
			t.Errorf("notice lacks %q:\n%s", want, notice)
		}
	}
	for _, unwanted := range []string{"Refine plan.md", "## plan.md", "## Journal", "Reason:"} {
		if strings.Contains(notice, unwanted) {
			t.Errorf("notice has %q:\n%s", unwanted, notice)
		}
	}

	back := harness.PhaseNotice(harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhasePlan, TicketDir: "/t"}, domain.PhaseReview, "the API  shape\nchanged")
	for _, want := range []string{"from review back to plan", "Reason: the API shape changed.", "Refine plan.md"} {
		if !strings.Contains(back, want) {
			t.Errorf("backward notice lacks %q:\n%s", want, back)
		}
	}
	if strings.Contains(back, "## manual-tests.md") || strings.Contains(back, "Commit each change") {
		t.Errorf("a plan notice carries later phases' rules:\n%s", back)
	}
}

func TestThePromptStillCarriesTheSameRulesAsANotice(t *testing.T) {
	r := harness.Request{Ticket: ticket("api", "web"), Service: "api", Phase: domain.PhaseTest, TicketDir: ticketDir(t, artifacts), Dir: "/w"}
	prompt := promptOf(launch(t, r))
	notice := harness.PhaseNotice(r, domain.PhaseImplement, "")
	rules := notice[strings.Index(notice, "## Rules"):]
	if !strings.Contains(prompt, rules) {
		t.Errorf("the prompt's rules differ from the notice's:\nnotice rules:\n%s\nprompt:\n%s", rules, prompt)
	}
}

func TestAModelIsPassedOnlyWhenSet(t *testing.T) {
	r := harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhasePlan, TicketDir: ticketDir(t, artifacts), Dir: "/w"}
	if cmd := strings.Join(launch(t, r).Command, " "); strings.Contains(cmd, "--model") {
		t.Errorf("command has --model without one set: %s", cmd)
	}
	r.Model = "claude-sonnet-5-5"
	cmd := launch(t, r).Command
	i := slices.Index(cmd, "--model")
	if i < 0 || cmd[i+1] != "claude-sonnet-5-5" || i > slices.Index(cmd, "--") {
		t.Errorf("command = %v, want --model claude-sonnet-5-5 before --", cmd)
	}
}

func TestAReviewerGetsAReviewersPromptNotACodersRules(t *testing.T) {
	r := harness.Request{Ticket: ticket("api"), Service: "review", ReviewOf: "api", Phase: domain.PhaseImplement, TicketDir: ticketDir(t, artifacts), AgentTicketDir: "/rig/ticket", Dir: "/w", HookCommand: "rig agent-event"}
	prompt := promptOf(launch(t, r))
	for _, want := range []string{
		`reviewer of service "api"`, "find what is wrong", "Never commit", `"review.result"`, `"severity": "blocking" | "should-fix" | "nit"`,
		`"verdict"`, "No blocking findings", "Keep a finding's id", "/rig/ticket", "a claim to check", "## Journal", "Use a locale header", "first round",
	} {
		if !strings.Contains(prompt, want) {
			t.Errorf("reviewer prompt lacks %q:\n%s", want, prompt)
		}
	}
	for _, unwanted := range []string{"Commit each change", "Request the implement phase", "Work through tasks.md", "review.ready"} {
		if strings.Contains(prompt, unwanted) {
			t.Errorf("reviewer prompt has the coder's %q", unwanted)
		}
	}
}

func TestAReviewedCoderIsToldHowTheLoopWorksInImplement(t *testing.T) {
	r := harness.Request{Ticket: ticket("api"), Service: "api", Reviewed: true, Phase: domain.PhaseImplement, TicketDir: ticketDir(t, artifacts), Dir: "/w"}
	prompt := promptOf(launch(t, r))
	for _, want := range []string{`"review.ready"`, `"review.reply"`, `"status": "fixed" | "disagree" | "question"`, "until the review passes"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("coder prompt lacks %q", want)
		}
	}
	if notice := harness.PhaseNotice(r, domain.PhaseReview, "fix the empty case"); !strings.Contains(notice, `"review.ready"`) {
		t.Error("a phase notice back to implement does not carry the review rules")
	}
	r.Reviewed = false
	if strings.Contains(promptOf(launch(t, r)), "review.ready") {
		t.Error("an unreviewed coder is told about a review")
	}
	r.Reviewed, r.Phase = true, domain.PhasePlan
	if strings.Contains(promptOf(launch(t, r)), "review.ready") {
		t.Error("the review rules appear outside implement")
	}
}

func TestFromImplementOnTheAgentKeepsPRMdAsPublishedText(t *testing.T) {
	dir := ticketDir(t, artifacts)
	for _, phase := range []domain.Phase{domain.PhasePlan, domain.PhaseImplement, domain.PhaseTest, domain.PhaseReview} {
		prompt := promptOf(launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: phase, TicketDir: dir, Dir: "/w"}))
		if phase == domain.PhasePlan {
			if strings.Contains(prompt, "pr.md") {
				t.Errorf("the plan phase mentions pr.md:\n%s", prompt)
			}
			continue
		}
		for _, want := range []string{"## pr.md", "pull request description", "publishes it as written", "no local paths", "plan.md, tasks.md, manual-tests.md and pr.md"} {
			if !strings.Contains(prompt, want) {
				t.Errorf("%s prompt lacks %q", phase, want)
			}
		}
		if strings.Contains(prompt, "## api") {
			t.Errorf("a one-service ticket is told to write a section")
		}
	}
	multi := promptOf(launch(t, harness.Request{Ticket: ticket("api", "web"), Service: "web", Phase: domain.PhaseImplement, TicketDir: dir, Dir: "/w"}))
	if !strings.Contains(multi, "`## web`") {
		t.Errorf("a multi-service agent is not told its section:\n%s", multi)
	}
	reviewed := promptOf(launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Reviewed: true, Phase: domain.PhaseImplement, TicketDir: dir, Dir: "/w"}))
	if !strings.Contains(reviewed, "Before each \"review.ready\", make pr.md") {
		t.Errorf("a reviewed coder is not told to update pr.md before review.ready")
	}
}

func TestTheReviewerChecksPRMd(t *testing.T) {
	files := map[string]string{"plan.md": "# Plan\n", "pr.md": "<!-- stub -->\nAdds a locale header.\n"}
	r := harness.Request{Ticket: ticket("api"), Service: "review", ReviewOf: "api", Phase: domain.PhaseImplement, TicketDir: ticketDir(t, files), AgentTicketDir: "/rig/ticket", Dir: "/w"}
	prompt := promptOf(launch(t, r))
	for _, want := range []string{"## pr.md (the coder's)", "Adds a locale header.", "a leak is blocking"} {
		if !strings.Contains(prompt, want) {
			t.Errorf("reviewer prompt lacks %q:\n%s", want, prompt)
		}
	}
}

const resumeID = "0b6f5a4e-1c2d-4e3f-8a9b-0c1d2e3f4a5b"

func TestAResumedLaunchPassesTheSessionAndNoPrompt(t *testing.T) {
	dir := ticketDir(t, artifacts)
	l := launch(t, harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhaseImplement, TicketDir: dir, Dir: "/work/api", ResumeSession: resumeID})
	cmd := strings.Join(l.Command, " ")
	if !strings.Contains(cmd, "--resume "+resumeID) || strings.Contains(cmd, "You are the agent") || slices.Contains(l.Command, "--") {
		t.Errorf("command = %s", cmd)
	}
	h, _ := harness.Get("claude-code")
	if _, err := h.Command(harness.Request{Ticket: ticket("api"), Service: "api", Phase: domain.PhaseImplement, TicketDir: dir, Dir: "/work/api", ResumeSession: "--dangerously-skip-permissions"}); err == nil {
		t.Error("an id that is not a session id was accepted")
	}
}

func TestLatestSessionIsTheNewestTranscriptOfASession(t *testing.T) {
	cfg := t.TempDir()
	proj := filepath.Join(cfg, "projects", "-work")
	os.MkdirAll(filepath.Join(proj, "11111111-1111-4111-8111-111111111111", "subagents"), 0o700)
	older := filepath.Join(proj, "11111111-1111-4111-8111-111111111111.jsonl")
	newer := filepath.Join(proj, resumeID+".jsonl")
	sub := filepath.Join(proj, "11111111-1111-4111-8111-111111111111", "subagents", "agent-1.jsonl")
	for _, p := range []string{older, newer, sub} {
		os.WriteFile(p, []byte("{}\n"), 0o600)
	}
	os.Chtimes(older, time.Unix(1000, 0), time.Unix(1000, 0))
	os.Chtimes(newer, time.Unix(2000, 0), time.Unix(2000, 0))
	os.Chtimes(sub, time.Unix(3000, 0), time.Unix(3000, 0)) // a subagent file is never a session
	if got := harness.LatestSession(cfg); got != resumeID {
		t.Errorf("LatestSession = %q, want %q", got, resumeID)
	}
	if got := harness.LatestSession(t.TempDir()); got != "" {
		t.Errorf("no transcripts: %q", got)
	}
}
