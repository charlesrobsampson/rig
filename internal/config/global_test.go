package config_test

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/charlesrobsampson/rig/internal/config"
	"github.com/charlesrobsampson/rig/internal/domain"
)

type env map[string]string

func (e env) get(k string) string { return e[k] }

// load writes doc as the config file (or none when doc is empty) and loads it.
func load(t *testing.T, doc string, e env) (config.Global, error) {
	t.Helper()
	home := t.TempDir()
	opts := config.GlobalOptions{Env: e.get, UserHome: func() (string, error) { return home, nil }}
	if doc != "" {
		path := filepath.Join(t.TempDir(), "config.json")
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		opts.Path = path
	}
	return config.LoadGlobal(opts)
}

func TestLoadGlobalDefaultsWhenTheImplicitFileIsMissing(t *testing.T) {
	home := t.TempDir()
	got, err := config.LoadGlobal(config.GlobalOptions{
		Env:      env{}.get,
		UserHome: func() (string, error) { return home, nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	checks := []struct {
		name      string
		got, want any
	}{
		{"harness", got.Defaults.Harness, "claude-code"},
		{"sandbox", got.Defaults.Sandbox, domain.SandboxContainer},
		{"terminal backend", got.Defaults.TerminalBackend, "herdr"},
		{"ticket source", got.Defaults.TicketSource, "manual"},
		{"network mode", got.Defaults.NetworkMode, domain.NetworkBridge},
		{"gates", got.Defaults.Policy.Gates, []domain.Gate{domain.GatePlanApproval, domain.GateReviewApproval}},
		{"push mode", got.Defaults.Policy.Push.Mode, domain.PushPR},
		{"max tickets", got.Limits.MaxActiveTickets, 8},
		{"branch prefix", got.Defaults.BranchPrefix, "rig/"},
		{"summarizer", got.Summarizer.Provider, "none"},
		{"egress allow", got.Egress.DefaultAllow, []string{"api.anthropic.com"}},
		{"egress ports", got.Egress.DefaultPorts, []int{443}},
		{"rig home", got.Paths.Home, filepath.Join(home, ".rig")},
		{"no auth profile by default", got.Auth.Default, ""},
	}
	for _, c := range checks {
		if !reflect.DeepEqual(c.got, c.want) {
			t.Errorf("%s = %v, want %v", c.name, c.got, c.want)
		}
	}
}

func TestLoadGlobalExplicitMissingFileIsAnError(t *testing.T) {
	_, err := config.LoadGlobal(config.GlobalOptions{Path: filepath.Join(t.TempDir(), "nope.json"), Env: env{}.get})
	if err == nil {
		t.Fatal("an explicitly requested config file that is missing must error")
	}
}

func TestLoadGlobalMergesAPartialFileOverDefaults(t *testing.T) {
	got, err := load(t, `{"limits":{"max_active_tickets":3},"defaults":{"sandbox":"host"}}`, env{})
	if err != nil {
		t.Fatal(err)
	}
	if got.Limits.MaxActiveTickets != 3 || got.Defaults.Sandbox != domain.SandboxHost {
		t.Errorf("overrides not applied: %+v", got)
	}
	if got.Defaults.Harness != "claude-code" || got.Defaults.Policy.Push.Mode != domain.PushPR || len(got.Defaults.Policy.Gates) != 2 {
		t.Errorf("untouched defaults were lost: %+v", got.Defaults)
	}
}

func TestLoadGlobalFileCanReplaceOrEmptyTheDefaultGates(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want []domain.Gate
	}{
		{"replaced", `{"defaults":{"policy":{"gates":["manual_test_signoff"]}}}`, []domain.Gate{domain.GateManualTestSignoff}},
		{"emptied", `{"defaults":{"policy":{"gates":[]}}}`, []domain.Gate{}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := load(t, tt.doc, env{})
			if err != nil {
				t.Fatal(err)
			}
			if !reflect.DeepEqual(got.Defaults.Policy.Gates, tt.want) {
				t.Errorf("gates = %#v, want %#v", got.Defaults.Policy.Gates, tt.want)
			}
		})
	}
}

func TestLoadGlobalRejectsBadConfigFiles(t *testing.T) {
	tests := []struct {
		name string
		doc  string
		want []string
	}{
		{"unknown key", `{"defaults":{"harnes":"x"}}`, []string{"harnes"}},
		{"unknown top-level key", `{"bogus":1}`, []string{"bogus"}},
		{"bad sandbox", `{"defaults":{"sandbox":"vm"}}`, []string{"sandbox", "vm"}},
		{"bad terminal backend", `{"defaults":{"terminal_backend":"zellij"}}`, []string{"terminal_backend", "zellij", "herdr", "tmux"}},
		{"empty harness", `{"defaults":{"harness":""}}`, []string{"harness"}},
		{"bad summarizer provider", `{"summarizer":{"provider":"gpt"}}`, []string{"summarizer.provider", "gpt"}},
		{"jira over plain http", `{"jira":{"base_url":"http://jira.acme.com"}}`, []string{"jira.base_url", "https"}},
		{"github over plain http", `{"github":{"api_url":"http://ghe.acme.com/api/v3"}}`, []string{"github.api_url", "https"}},
		{"jira that is not a url", `{"jira":{"base_url":"acme"}}`, []string{"jira.base_url"}},
		{"ollama without a model", `{"summarizer":{"provider":"ollama"}}`, []string{"summarizer.model", "ollama"}},
		{"bad branch prefix", `{"defaults":{"branch_prefix":"no slash"}}`, []string{"defaults.branch_prefix", "no slash"}},
		{"zero ticket cap", `{"limits":{"max_active_tickets":0}}`, []string{"max_active_tickets"}},
		{"syntax error reports a line", "{\n  \"limits\": {\n    \"max_active_tickets\": }\n}", []string{"line 3"}},
		{"wrong value type", `{"limits":{"max_active_tickets":"many"}}`, []string{"max_active_tickets"}},
		{"relative rig home", `{"paths":{"home":"rig-home"}}`, []string{"paths.home", "absolute"}},
		{"relative ca cert", `{"docker":{"extra_ca_certs":["certs/corp.pem"]}}`, []string{"docker.extra_ca_certs", "absolute"}},
		{"relative agent config", `{"defaults":{"agent_config":["claude-roles"]}}`, []string{"defaults.agent_config[0]", "absolute"}},
		{"port range below 1024", `{"docker":{"port_range":{"min":80,"max":2000}}}`, []string{"docker.port_range", "80-2000"}},
		{"port range above 65535", `{"docker":{"port_range":{"min":41000,"max":70000}}}`, []string{"docker.port_range", "70000"}},
		{"port range backwards", `{"docker":{"port_range":{"min":42000,"max":41000}}}`, []string{"docker.port_range", "42000-41000"}},
		{"relative env file", `{"secrets":{"env_file":"secrets.env"}}`, []string{"secrets.env_file", "absolute"}},
		{"empty keychain service", `{"secrets":{"keychain_service":""}}`, []string{"secrets.keychain_service"}},
		{"empty agent base", `{"docker":{"agent_base":""}}`, []string{"docker.agent_base"}},
		{"zero pids limit", `{"docker":{"agent_pids_limit":0}}`, []string{"docker.agent_pids_limit"}},
		{"zero raw transcript days", `{"closeout":{"transcripts_raw_days":0}}`, []string{"closeout", "transcripts_raw_days"}},
		{"keep shorter than raw", `{"closeout":{"transcripts_raw_days":60,"transcripts_keep_days":30}}`, []string{"closeout", "transcripts_keep_days"}},
		{"zero build cache", `{"closeout":{"build_cache_keep_gb":0}}`, []string{"closeout", "build_cache_keep_gb"}},
		{"empty claude version", `{"docker":{"claude_version":""}}`, []string{"docker.claude_version"}},
		{"empty agent package", `{"docker":{"agent_packages":["libnss3",""]}}`, []string{"docker.agent_packages[1]"}},
		{"agent package with a space", `{"docker":{"agent_packages":["libnss3 curl"]}}`, []string{"docker.agent_packages[0]", "libnss3 curl"}},
		{"agent package with shell", `{"docker":{"agent_packages":["x;rm -rf /"]}}`, []string{"docker.agent_packages[0]"}},
		{"agent package with substitution", `{"docker":{"agent_packages":["$(id)"]}}`, []string{"docker.agent_packages[0]"}},
		{"agent package starting with a dash", `{"docker":{"agent_packages":["-y"]}}`, []string{"docker.agent_packages[0]"}},
		{"unknown agent browser", `{"docker":{"agent_browsers":["firefox"]}}`, []string{"docker.agent_browsers[0]", "firefox"}},
		{"empty agent browser", `{"docker":{"agent_browsers":["chromium",""]}}`, []string{"docker.agent_browsers[1]"}},
		{"duplicate agent browser", `{"docker":{"agent_browsers":["chromium","chromium"]}}`, []string{"docker.agent_browsers[1]", "twice"}},
		{"duplicate agent package", `{"docker":{"agent_packages":["libnss3","libgbm1","libnss3"]}}`, []string{"docker.agent_packages[2]", "libnss3", "twice"}},
		{"bad egress host", `{"egress":{"default_allow":["bad host!"]}}`, []string{"egress.default_allow", "bad host!"}},
		{"bad egress port", `{"egress":{"default_ports":[70000]}}`, []string{"egress.default_ports", "70000"}},
		{"several problems reported together", `{"limits":{"max_active_tickets":0},"defaults":{"harness":""}}`, []string{"max_active_tickets", "harness"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(t, tt.doc, env{})
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
		})
	}
}

func TestLoadGlobalExpandsTildeInPaths(t *testing.T) {
	home := t.TempDir()
	path := filepath.Join(t.TempDir(), "config.json")
	if err := os.WriteFile(path, []byte(`{"paths":{"home":"~/rigwork"},"docker":{"extra_ca_certs":["~/certs/corp.pem"]},"defaults":{"agent_config":["~/roles"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := config.LoadGlobal(config.GlobalOptions{Path: path, Env: env{}.get, UserHome: func() (string, error) { return home, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, "rigwork"); got.Paths.Home != want {
		t.Errorf("home = %q, want %q", got.Paths.Home, want)
	}
	if want := filepath.Join(home, "certs", "corp.pem"); !reflect.DeepEqual(got.Docker.ExtraCACerts, []string{want}) {
		t.Errorf("extra_ca_certs = %v, want [%s]", got.Docker.ExtraCACerts, want)
	}
	if want := filepath.Join(home, "roles"); !reflect.DeepEqual(got.Defaults.AgentConfig, []string{want}) {
		t.Errorf("agent_config = %v, want [%s]", got.Defaults.AgentConfig, want)
	}
}

func TestLoadGlobalEnvironmentOverrides(t *testing.T) {
	t.Run("RIG_CONFIG selects the file", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "elsewhere.json")
		if err := os.WriteFile(path, []byte(`{"limits":{"max_active_tickets":2}}`), 0o600); err != nil {
			t.Fatal(err)
		}
		got, err := config.LoadGlobal(config.GlobalOptions{Env: env{"RIG_CONFIG": path}.get, UserHome: func() (string, error) { return t.TempDir(), nil }})
		if err != nil || got.Limits.MaxActiveTickets != 2 {
			t.Fatalf("got %+v, %v", got.Limits, err)
		}
	})
	t.Run("an explicit Path beats RIG_CONFIG", func(t *testing.T) {
		dir := t.TempDir()
		flagPath, envPath := filepath.Join(dir, "flag.json"), filepath.Join(dir, "env.json")
		os.WriteFile(flagPath, []byte(`{"limits":{"max_active_tickets":5}}`), 0o600)
		os.WriteFile(envPath, []byte(`{"limits":{"max_active_tickets":6}}`), 0o600)
		got, err := config.LoadGlobal(config.GlobalOptions{Path: flagPath, Env: env{"RIG_CONFIG": envPath}.get})
		if err != nil || got.Limits.MaxActiveTickets != 5 {
			t.Fatalf("got %+v, %v", got.Limits, err)
		}
	})
	t.Run("RIG_HOME beats the file and the default", func(t *testing.T) {
		home := t.TempDir()
		got, err := load(t, `{"paths":{"home":"/from/file"}}`, env{"RIG_HOME": home})
		if err != nil || got.Paths.Home != home {
			t.Fatalf("home = %q, %v, want %q", got.Paths.Home, err, home)
		}
	})
}

func TestLoadGlobalAuthProfiles(t *testing.T) {
	valid := `{"auth":{"default":"work","profiles":{
		"work":    {"type":"oauth_token","secrets":["CLAUDE_CODE_OAUTH_TOKEN_WORK"]},
		"api":     {"type":"api_key","secrets":["ANTHROPIC_API_KEY"]},
		"gateway": {"type":"auth_token","secrets":["GATEWAY_TOKEN"],"env":{"ANTHROPIC_BASE_URL":"https://gateway.internal"}},
		"cloud":   {"type":"bedrock","env":{"AWS_REGION":"us-east-1"}},
		"vertex":  {"type":"vertex"},
		"foundry": {"type":"foundry","secrets":["ANTHROPIC_FOUNDRY_API_KEY"]},
		"me":      {"type":"host_login"}
	}}}`
	got, err := load(t, valid, env{})
	if err != nil {
		t.Fatalf("valid profiles rejected: %v", err)
	}
	if got.Auth.Default != "work" || len(got.Auth.Profiles) != 7 || got.Auth.Profiles["gateway"].Type != domain.AuthAuthToken {
		t.Errorf("auth = %+v", got.Auth)
	}

	tests := []struct {
		name string
		doc  string
		want []string
	}{
		{"default names a missing profile", `{"auth":{"default":"ghost","profiles":{}}}`, []string{"auth.default", "ghost"}},
		{"unknown type", `{"auth":{"profiles":{"p":{"type":"magic"}}}}`, []string{"magic"}},
		{"missing type", `{"auth":{"profiles":{"p":{"secrets":["A"]}}}}`, []string{"auth.profiles.p.type", "required"}},
		{"token profile without a secret name", `{"auth":{"profiles":{"p":{"type":"oauth_token"}}}}`, []string{"auth.profiles.p.secrets", "oauth_token"}},
		{"host login with secrets", `{"auth":{"profiles":{"p":{"type":"host_login","secrets":["A"]}}}}`, []string{"auth.profiles.p.secrets", "host_login"}},
		{"secret value instead of a name", `{"auth":{"profiles":{"p":{"type":"api_key","secrets":["sk-ant-api03-abcdefghijklmnopqrstuvwxyz"]}}}}`, []string{"auth.profiles.p.secrets", "environment variable name"}},
		{"secret-looking env value", `{"auth":{"profiles":{"p":{"type":"bedrock","env":{"AWS_SECRET_ACCESS_KEY":"aZ3kLm9QpR7sT2vXyB5nC8dE1fG4hJ6uWq0"}}}}}`, []string{"auth.profiles.p.env.AWS_SECRET_ACCESS_KEY", "secret"}},
		{"bad profile name", `{"auth":{"profiles":{"Bad Name":{"type":"host_login"}}}}`, []string{"Bad Name"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := load(t, tt.doc, env{})
			if err == nil {
				t.Fatal("expected an error")
			}
			for _, want := range tt.want {
				if !strings.Contains(err.Error(), want) {
					t.Errorf("error %q does not mention %q", err, want)
				}
			}
			if strings.Contains(err.Error(), "sk-ant-api03-abcdefghijklmnopqrstuvwxyz") || strings.Contains(err.Error(), "aZ3kLm9QpR7sT2vXyB5nC8dE1fG4hJ6uWq0") {
				t.Errorf("error echoes a secret-looking value: %v", err)
			}
		})
	}
}

func TestDerivedPathsLiveUnderRigHome(t *testing.T) {
	home := t.TempDir()
	got, err := load(t, "", env{"RIG_HOME": home})
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]string{
		"socket":  filepath.Join(home, "rigd.sock"),
		"pid":     filepath.Join(home, "rigd.pid"),
		"log":     filepath.Join(home, "rigd.log"),
		"store":   filepath.Join(home, "store.json"),
		"tickets": filepath.Join(home, "tickets"),
	}
	have := map[string]string{
		"socket":  got.SocketPath(),
		"pid":     got.PIDPath(),
		"log":     got.LogPath(),
		"store":   got.StorePath(),
		"tickets": got.TicketsDir(),
	}
	if !reflect.DeepEqual(have, want) {
		t.Errorf("paths = %v, want %v", have, want)
	}
}

// machine writes the machine config (<home>/.config/rig/config.json) and a vessel config
// elsewhere, and loads the vessel over the machine.
func loadOver(t *testing.T, machine, vessel string) (config.Global, config.Sources, string, error) {
	t.Helper()
	home := t.TempDir()
	opts := config.GlobalOptions{Env: env{}.get, UserHome: func() (string, error) { return home, nil }}
	if machine != "" {
		path := config.DefaultConfigFile(home)
		if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(machine), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if vessel != "" {
		opts.Path = filepath.Join(t.TempDir(), "vessel.json")
		if err := os.WriteFile(opts.Path, []byte(vessel), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	g, src, err := config.LoadGlobalResolved(opts)
	return g, src, home, err
}

const machineDoc = `{
  "paths": {"home": "/machine/home"},
  "auth": {"default": "me", "profiles": {"me": {"type": "host_login"}}},
  "docker": {"extra_ca_certs": ["/certs/a.pem", "/certs/b.pem"], "agent_base": "machine:1"},
  "limits": {"max_active_tickets": 3}
}`

func TestAVesselInheritsWhatItDoesNotSetFromTheMachineConfig(t *testing.T) {
	g, src, _, err := loadOver(t, machineDoc, `{"paths": {"home": "/vessel/home"}, "docker": {"port_range": {"min": 42000, "max": 42999}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if g.Auth.Default != "me" || g.Auth.Profiles["me"].Type != domain.AuthHostLogin {
		t.Errorf("auth not inherited: %+v", g.Auth)
	}
	if !reflect.DeepEqual(g.Docker.ExtraCACerts, []string{"/certs/a.pem", "/certs/b.pem"}) || g.Docker.AgentBase != "machine:1" {
		t.Errorf("docker not inherited: %+v", g.Docker)
	}
	if g.Docker.PortRange.Min != 42000 || g.Limits.MaxActiveTickets != 3 {
		t.Errorf("merge wrong: %+v %+v", g.Docker, g.Limits)
	}
	for key, want := range map[string]string{
		"auth.default": "machine", "docker.extra_ca_certs": "machine", "docker.port_range.min": "vessel",
		"paths.home": "vessel", "limits.max_active_tickets": "machine", "defaults.harness": "default",
	} {
		if src.Keys[key] != want {
			t.Errorf("source of %s = %q, want %q", key, src.Keys[key], want)
		}
	}
}

func TestAVesselsOwnValueWinsAndItsListReplacesTheMachinesWhole(t *testing.T) {
	g, src, _, err := loadOver(t, machineDoc, `{"paths":{"home":"/v"},"limits":{"max_active_tickets":5},"docker":{"extra_ca_certs":["/certs/c.pem"]},"auth":{"profiles":{"work":{"type":"host_login"}}}}`)
	if err != nil {
		t.Fatal(err)
	}
	if g.Limits.MaxActiveTickets != 5 {
		t.Errorf("limit = %d", g.Limits.MaxActiveTickets)
	}
	if !reflect.DeepEqual(g.Docker.ExtraCACerts, []string{"/certs/c.pem"}) {
		t.Errorf("list was not replaced: %v", g.Docker.ExtraCACerts)
	}
	if len(g.Auth.Profiles) != 2 || g.Auth.Default != "me" {
		t.Errorf("objects should merge key by key: %+v", g.Auth)
	}
	if src.Keys["docker.extra_ca_certs"] != "vessel" || src.Keys["limits.max_active_tickets"] != "vessel" {
		t.Errorf("sources: %v", src.Keys)
	}
}

func TestPathsHomeIsNeverInherited(t *testing.T) {
	g, src, home, err := loadOver(t, machineDoc, `{"limits":{"max_active_tickets":5}}`)
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(home, ".rig"); g.Paths.Home != want {
		t.Errorf("home = %s, want %s", g.Paths.Home, want)
	}
	if src.Keys["paths.home"] != "default" {
		t.Errorf("source of paths.home = %q", src.Keys["paths.home"])
	}
}

func TestTheMachineConfigLoadsAloneAndAMissingOneIsFine(t *testing.T) {
	g, _, _, err := loadOver(t, machineDoc, "")
	if err != nil || g.Paths.Home != "/machine/home" {
		t.Errorf("machine alone: %v %s", err, g.Paths.Home)
	}
	g, _, _, err = loadOver(t, "", `{"limits":{"max_active_tickets":2}}`)
	if err != nil || g.Limits.MaxActiveTickets != 2 {
		t.Errorf("no machine file: %v", err)
	}
}

func TestTheMachineFileAsTheVesselIsNotMergedWithItself(t *testing.T) {
	home := t.TempDir()
	path := config.DefaultConfigFile(home)
	os.MkdirAll(filepath.Dir(path), 0o700)
	os.WriteFile(path, []byte(machineDoc), 0o600)
	g, src, err := config.LoadGlobalResolved(config.GlobalOptions{Path: path, Env: env{}.get, UserHome: func() (string, error) { return home, nil }})
	if err != nil || g.Paths.Home != "/machine/home" || src.Keys["paths.home"] != "vessel" {
		t.Errorf("%v %s %v", err, g.Paths.Home, src.Keys["paths.home"])
	}
}

func TestABadMachineConfigNamesItself(t *testing.T) {
	_, _, _, err := loadOver(t, `{"nope": 1}`, `{}`)
	if err == nil || !strings.Contains(err.Error(), "config.json") {
		t.Errorf("err = %v", err)
	}
}

func TestANullInTheVesselIsAnUnsetKeyAndTheMachineValueStays(t *testing.T) {
	g, src, _, err := loadOver(t, machineDoc, `{"limits":{"max_active_tickets":null}}`)
	if err != nil {
		t.Fatal(err)
	}
	if g.Limits.MaxActiveTickets != 3 || src.Keys["limits.max_active_tickets"] != "machine" {
		t.Errorf("limit %d from %s", g.Limits.MaxActiveTickets, src.Keys["limits.max_active_tickets"])
	}
}

func TestCloseoutDefaultsAreThirtyDaysAYearAndTenGigabytes(t *testing.T) {
	got, err := load(t, `{}`, env{})
	if err != nil {
		t.Fatal(err)
	}
	if want := (config.Closeout{TranscriptsRawDays: 30, TranscriptsKeepDays: 365, BuildCacheKeepGB: 10}); got.Closeout != want {
		t.Errorf("closeout = %+v, want %+v", got.Closeout, want)
	}
	got, err = load(t, `{"closeout":{"transcripts_raw_days":7,"build_cache_keep_gb":2}}`, env{})
	if err != nil || got.Closeout.TranscriptsRawDays != 7 || got.Closeout.TranscriptsKeepDays != 365 || got.Closeout.BuildCacheKeepGB != 2 {
		t.Errorf("closeout = %+v, %v; want only the given settings changed", got.Closeout, err)
	}
}

func TestAgentPackagesDefaultToNoneAndAValidListIsKept(t *testing.T) {
	g, err := load(t, `{}`, env{})
	if err != nil {
		t.Fatal(err)
	}
	if len(g.Docker.AgentPackages) != 0 {
		t.Errorf("default agent_packages = %v, want none", g.Docker.AgentPackages)
	}
	g, err = load(t, `{"docker":{"agent_packages":["libnss3","libatk1.0-0","libstdc++6","g++=4:12.2.0-3","libc6:amd64"]}}`, env{})
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"libnss3", "libatk1.0-0", "libstdc++6", "g++=4:12.2.0-3", "libc6:amd64"}; !reflect.DeepEqual(g.Docker.AgentPackages, want) {
		t.Errorf("agent_packages = %v, want %v", g.Docker.AgentPackages, want)
	}
}

func TestAVesselsAgentPackagesReplaceTheMachinesWhole(t *testing.T) {
	g, src, _, err := loadOver(t, `{"docker":{"agent_packages":["libnss3","libgbm1"]}}`, `{"paths":{"home":"/v"},"docker":{"agent_packages":["libasound2"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g.Docker.AgentPackages, []string{"libasound2"}) || src.Keys["docker.agent_packages"] != "vessel" {
		t.Errorf("packages = %v, source %q", g.Docker.AgentPackages, src.Keys["docker.agent_packages"])
	}
	g, src, _, err = loadOver(t, `{"docker":{"agent_packages":["libnss3","libgbm1"]}}`, `{"paths":{"home":"/v"}}`)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g.Docker.AgentPackages, []string{"libnss3", "libgbm1"}) || src.Keys["docker.agent_packages"] != "machine" {
		t.Errorf("packages = %v, source %q", g.Docker.AgentPackages, src.Keys["docker.agent_packages"])
	}
}

func TestAgentBrowsersDefaultToNoneAndAVesselsListReplacesTheMachinesWhole(t *testing.T) {
	g, err := load(t, `{}`, env{})
	if err != nil || len(g.Docker.AgentBrowsers) != 0 {
		t.Fatalf("default = %v, %v", g.Docker.AgentBrowsers, err)
	}
	g, src, _, err := loadOver(t, `{"docker":{"agent_browsers":["chromium"]}}`, `{"paths":{"home":"/v"},"docker":{"agent_browsers":["chromium-headless-shell"]}}`)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(g.Docker.AgentBrowsers, []string{"chromium-headless-shell"}) || src.Keys["docker.agent_browsers"] != "vessel" {
		t.Errorf("browsers = %v, source %q", g.Docker.AgentBrowsers, src.Keys["docker.agent_browsers"])
	}
}
