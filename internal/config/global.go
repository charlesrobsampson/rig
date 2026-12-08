package config

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/charlesrobsampson/rig/internal/domain"
)

type Global struct {
	Summarizer Summarizer `json:"summarizer"`
	Defaults   Defaults   `json:"defaults"`
	Limits     Limits     `json:"limits"`
	Paths      Paths      `json:"paths"`
	Auth       Auth       `json:"auth"`
	Secrets    Secrets    `json:"secrets"`
	Docker     Docker     `json:"docker"`
	Egress     Egress     `json:"egress"`
	Jira       Jira       `json:"jira"`
	GitHub     GitHub     `json:"github"`
	Closeout   Closeout   `json:"closeout"`
	// Machine is the cap every daemon on the machine honours together (docs/formats.md
	// "The machine's cap"). It is read from the machine layer only.
	Machine Machine `json:"machine"`
	// Sea is an optional label for the vessel, shown and filtered by `rig fleet`.
	Sea string `json:"sea,omitempty"`
}

// Machine is the machine-wide cap. Zero means no cap: with neither set, nothing changes.
type Machine struct {
	// MaxAgents is how many agents may run at once across every vessel on the machine.
	MaxAgents int `json:"max_agents,omitempty"`
	// MaxMonthUSD stops new agent launches once the vessels' spend this month reaches it.
	MaxMonthUSD float64 `json:"max_month_usd,omitempty"`
	// Record is the shared slot record (not a setting: <user home>/.config/rig/machine-slots.json).
	Record string `json:"-"`
}

// MachineRecordFile is the shared record of the agents running on this machine.
func MachineRecordFile(userHome string) string {
	return filepath.Join(userHome, ".config", "rig", "machine-slots.json")
}

// Closeout says how long a finished ticket's record is kept in each form
// (docs/formats.md §17). The periods run from the day the ticket finished.
//
// A Global built by hand (a test) with zeros gets the defaults from WithDefaults.
type Closeout struct {
	// TranscriptsRawDays is how long the agents' transcripts stay as they were written;
	// after it they are gzipped.
	TranscriptsRawDays int `json:"transcripts_raw_days"`
	// TranscriptsKeepDays is how long the compressed transcripts are kept; after it they
	// are deleted, the ticket's stats being kept in closeout.json.
	TranscriptsKeepDays int `json:"transcripts_keep_days"`
	// BuildCacheKeepGB is what the Docker build cache is cut down to after a closeout.
	BuildCacheKeepGB int `json:"build_cache_keep_gb"`
}

// GitHub says where to read issues from for `rig new --from github:owner/repo#123`. The
// credential is the optional GITHUB_TOKEN secret: public repositories work without one.
type GitHub struct {
	// APIURL is the API root, https://api.github.com when empty; for GitHub Enterprise,
	// https://github.example.com/api/v3.
	APIURL string `json:"api_url,omitempty"`
}

// Jira says where to read issues from for `rig new --from jira:KEY`. The credential is
// the JIRA_API_TOKEN secret (Keychain or .env), never part of the config.
type Jira struct {
	// BaseURL is the Jira site, like https://acme.atlassian.net.
	BaseURL string `json:"base_url,omitempty"`
	// Email is the Atlassian Cloud account the API token belongs to; leave it out for a
	// Server/Data Center personal access token.
	Email string `json:"email,omitempty"`
}

type Summarizer struct {
	Provider string `json:"provider"`
	Model    string `json:"model,omitempty"`
	Endpoint string `json:"endpoint,omitempty"`
}

type Defaults struct {
	Harness         string             `json:"harness"`
	Sandbox         domain.Sandbox     `json:"sandbox"`
	TerminalBackend string             `json:"terminal_backend"`
	TicketSource    string             `json:"ticket_source"`
	NetworkMode     domain.NetworkMode `json:"network_mode"`
	// BranchPrefix starts the default branch name of new tickets: <prefix><ticket>/<service>.
	BranchPrefix string        `json:"branch_prefix"`
	Policy       domain.Policy `json:"policy"`
	// AgentConfig is what a ticket without agent_config gets (docs/formats.md §4).
	AgentConfig []string `json:"agent_config,omitempty"`
}

type Limits struct {
	MaxActiveTickets int `json:"max_active_tickets"`
}

type Paths struct {
	Home string `json:"home"`
}

type Auth struct {
	Default  string                 `json:"default,omitempty"`
	Profiles map[string]AuthProfile `json:"profiles,omitempty"`
}

// AuthProfile names the secrets it needs; their values come from the secrets
// resolver and never appear in config.
type AuthProfile struct {
	Type    domain.AuthType   `json:"type"`
	Secrets []string          `json:"secrets,omitempty"`
	Env     map[string]string `json:"env,omitempty"`
}

// Secrets says where secret values come from: the macOS Keychain (generic passwords of
// service KeychainService, account = the secret's name) first, then the EnvFile.
type Secrets struct {
	KeychainService string `json:"keychain_service"`
	EnvFile         string `json:"env_file,omitempty"`
}

type Docker struct {
	ExtraCACerts []string `json:"extra_ca_certs,omitempty"`
	// PortRange is where host ports for service containers are allocated.
	PortRange PortRange `json:"port_range"`
	// AgentBase is the image an agent runs on when its service has no Dockerfile.
	AgentBase string `json:"agent_base"`
	// ClaudeVersion is what the agent image's installer is asked for ("latest" by default).
	ClaudeVersion string `json:"claude_version"`
	// AgentPackages are system packages installed into the agent image when it is built,
	// by the base image's package manager (apt-get or apk): the libraries a headless
	// browser needs, say. Empty by default, and then the image is unchanged.
	AgentPackages []string `json:"agent_packages,omitempty"`
	// AgentBrowsers are Playwright browsers fetched on the host when the agent image is
	// built and copied into it (AgentBrowserChoices). Empty by default: image unchanged.
	AgentBrowsers []string `json:"agent_browsers,omitempty"`
	// AgentPidsLimit caps the processes in each agent container, so one runaway ticket
	// cannot exhaust the Docker VM for the others.
	AgentPidsLimit int `json:"agent_pids_limit"`
}

// agentPackageName is what a package name may look like: no space, quote or shell
// character, so a name cannot add to the install command it is put in.
var agentPackageName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.+_:=~-]*$`)

// ValidPackageName reports whether name may be listed in docker.agent_packages. The
// agent image builder checks names with it too, so the two cannot disagree.
func ValidPackageName(name string) bool { return agentPackageName.MatchString(name) }

// AgentBrowserChoices are the browsers docker.agent_browsers may name.
var AgentBrowserChoices = []string{"chromium", "chromium-headless-shell"}

// ValidBrowser reports whether name may be listed in docker.agent_browsers.
func ValidBrowser(name string) bool {
	for _, c := range AgentBrowserChoices {
		if c == name {
			return true
		}
	}
	return false
}

type PortRange struct {
	Min int `json:"min"`
	Max int `json:"max"`
}

type Egress struct {
	DefaultAllow []string `json:"default_allow"`
	DefaultPorts []int    `json:"default_ports"`
}

// WithDefaults replaces a zero setting with its default.
func (c Closeout) WithDefaults() Closeout {
	d := defaultGlobal("").Closeout
	if c.TranscriptsRawDays == 0 {
		c.TranscriptsRawDays = d.TranscriptsRawDays
	}
	if c.TranscriptsKeepDays == 0 {
		c.TranscriptsKeepDays = d.TranscriptsKeepDays
	}
	if c.BuildCacheKeepGB == 0 {
		c.BuildCacheKeepGB = d.BuildCacheKeepGB
	}
	return c
}

// Locations under the rig home (docs/formats.md §2).
func (g Global) SocketPath() string { return filepath.Join(g.Paths.Home, "rigd.sock") }
func (g Global) PIDPath() string    { return filepath.Join(g.Paths.Home, "rigd.pid") }
func (g Global) LogPath() string    { return filepath.Join(g.Paths.Home, "rigd.log") }
func (g Global) StorePath() string  { return filepath.Join(g.Paths.Home, "store.json") }
func (g Global) TicketsDir() string { return filepath.Join(g.Paths.Home, "tickets") }

type GlobalOptions struct {
	// Path is the config file; empty means $RIG_CONFIG, then ~/.config/rig/config.json.
	Path     string
	Env      func(string) string
	UserHome func() (string, error)
}

var (
	branchPrefix = regexp.MustCompile(`^([A-Za-z0-9][A-Za-z0-9._-]*/)*$`)
	hostPattern  = regexp.MustCompile(`^(\*\.)?[a-z0-9]([a-z0-9.-]*[a-z0-9])?$`)
	terminals    = []string{"herdr", "tmux"}
	summarizers  = []string{"none", "ollama", "claude"}
)

func defaultGlobal(userHome string) Global {
	return Global{
		Summarizer: Summarizer{Provider: "none", Endpoint: "http://localhost:11434"},
		Defaults: Defaults{
			Harness:         "claude-code",
			Sandbox:         domain.SandboxContainer,
			TerminalBackend: "herdr",
			TicketSource:    "manual",
			NetworkMode:     domain.NetworkBridge,
			BranchPrefix:    "rig/",
			Policy: domain.Policy{
				Gates: []domain.Gate{domain.GatePlanApproval, domain.GateReviewApproval},
				Push:  domain.PushPolicy{Mode: domain.PushPR},
			},
		},
		Limits:   Limits{MaxActiveTickets: 8},
		Paths:    Paths{Home: filepath.Join(userHome, ".rig")},
		Egress:   Egress{DefaultAllow: []string{"api.anthropic.com"}, DefaultPorts: []int{443}},
		Secrets:  Secrets{KeychainService: "rig"},
		Docker:   Docker{PortRange: PortRange{Min: 41000, Max: 41999}, AgentBase: "debian:bookworm-slim", ClaudeVersion: "latest", AgentPidsLimit: 4096},
		Closeout: Closeout{TranscriptsRawDays: 30, TranscriptsKeepDays: 365, BuildCacheKeepGB: 10},
	}
}

// Sources says where each key of a resolved config came from.
type Sources struct {
	// Files are the config files read: "machine" (the machine layer) and "vessel" (the
	// chosen config), each present only when it was read.
	Files map[string]string `json:"files"`
	// Keys maps a key path ("docker.port_range.min"; a list or an empty value is one
	// key) to "vessel", "machine" or "default" (built in).
	Keys map[string]string `json:"keys"`
}

// LoadGlobal reads the config over the machine config and the built-in defaults. A
// missing file is fine when it was not asked for by name; unknown keys and invalid values
// are errors.
func LoadGlobal(opts GlobalOptions) (Global, error) {
	g, _, err := LoadGlobalResolved(opts)
	return g, err
}

// LoadGlobalResolved is LoadGlobal that also says where each key came from. The chosen
// config is read over the machine config (DefaultConfigFile): a key the vessel sets wins,
// objects merge key by key, lists and scalars are replaced whole, and paths.home is never
// inherited. When the chosen config is the machine config there is no second layer.
func LoadGlobalResolved(opts GlobalOptions) (Global, Sources, error) {
	getenv := opts.Env
	if getenv == nil {
		getenv = os.Getenv
	}
	userHome := opts.UserHome
	if userHome == nil {
		userHome = os.UserHomeDir
	}
	home, err := userHome()
	if err != nil {
		return Global{}, Sources{}, fmt.Errorf("find home directory: %w", err)
	}

	machinePath := DefaultConfigFile(home)
	path, explicit := opts.Path, opts.Path != ""
	if !explicit {
		if path = getenv("RIG_CONFIG"); path != "" {
			explicit = true
		} else {
			path = machinePath
		}
	}

	g := defaultGlobal(home)
	g.Machine.Record = MachineRecordFile(home)
	src := Sources{Files: map[string]string{}, Keys: map[string]string{}}
	base, err := json.Marshal(g)
	if err != nil {
		return Global{}, Sources{}, err
	}
	var layer map[string]any
	if err := json.Unmarshal(base, &layer); err != nil {
		return Global{}, Sources{}, err
	}
	flatten("", layer, "default", src.Keys)

	vesselData, err := os.ReadFile(path)
	haveVessel := err == nil
	switch {
	case err == nil:
		src.Files["vessel"] = path
	case errors.Is(err, fs.ErrNotExist) && !explicit:
	default:
		return Global{}, Sources{}, fmt.Errorf("read config: %w", err)
	}

	// A null is an unset key: dropped, so the machine's value stays.
	var vessel map[string]any
	if haveVessel {
		if err := json.Unmarshal(vesselData, &vessel); err != nil {
			if derr := decodeStrict(vesselData, &Global{}); derr != nil {
				err = derr // says the line
			}
			return Global{}, Sources{}, fmt.Errorf("parse %s: %w", path, err)
		}
		dropNulls(vessel)
		if _, ok := vessel["machine"]; ok && !sameFile(path, machinePath) {
			return Global{}, Sources{}, fmt.Errorf("invalid config %s:\n  - machine: is the machine's setting and is read only from %s, so one vessel cannot change it for the others", path, machinePath)
		}
	}

	var machineData []byte
	if !sameFile(path, machinePath) {
		switch data, err := os.ReadFile(machinePath); {
		case err == nil:
			machineData = data
			src.Files["machine"] = machinePath
		case errors.Is(err, fs.ErrNotExist):
		default:
			return Global{}, Sources{}, fmt.Errorf("read config: %w", err)
		}
	}

	decodeFrom := vesselData
	if machineData != nil {
		var machine map[string]any
		if err := json.Unmarshal(machineData, &machine); err != nil {
			return Global{}, Sources{}, fmt.Errorf("parse %s: %w", machinePath, err)
		}
		// Parse strictly first, so a bad machine file is named and its unknown keys fail.
		if err := decodeStrict(machineData, &Global{}); err != nil {
			return Global{}, Sources{}, fmt.Errorf("parse %s: %w", machinePath, err)
		}
		if paths, ok := machine["paths"].(map[string]any); ok {
			delete(paths, "home")
			if len(paths) == 0 {
				delete(machine, "paths")
			}
		}
		flatten("", machine, "machine", src.Keys)
		merged := machine
		if vessel != nil {
			merged = mergeJSON(machine, vessel)
		}
		if decodeFrom, err = json.Marshal(merged); err != nil {
			return Global{}, Sources{}, err
		}
	}
	flatten("", vessel, "vessel", src.Keys)
	if decodeFrom != nil {
		if err := decodeStrict(decodeFrom, &g); err != nil {
			return Global{}, Sources{}, fmt.Errorf("parse %s: %w", path, err)
		}
	}

	if rigHome := getenv("RIG_HOME"); rigHome != "" {
		g.Paths.Home = rigHome
	}
	g.Paths.Home = expandHome(g.Paths.Home, home)
	g.Secrets.EnvFile = expandHome(g.Secrets.EnvFile, home)
	for i, c := range g.Docker.ExtraCACerts {
		g.Docker.ExtraCACerts[i] = expandHome(c, home)
	}
	for i, p := range g.Defaults.AgentConfig {
		g.Defaults.AgentConfig[i] = expandHome(p, home)
	}

	if problems := validateGlobal(g); len(problems) > 0 {
		return Global{}, Sources{}, fmt.Errorf("invalid config %s:\n  - %s", path, strings.Join(problems, "\n  - "))
	}
	return g, src, nil
}

// sameFile reports whether two paths are one existing file.
func sameFile(a, b string) bool {
	x, err := os.Stat(a)
	if err != nil {
		return false
	}
	y, err := os.Stat(b)
	return err == nil && os.SameFile(x, y)
}

// mergeJSON lays over on top of under: objects merge key by key, anything else in over
// replaces what is under it.
func mergeJSON(under, over map[string]any) map[string]any {
	out := make(map[string]any, len(under)+len(over))
	for k, v := range under {
		out[k] = v
	}
	for k, v := range over {
		if o, ok := v.(map[string]any); ok {
			if u, ok := out[k].(map[string]any); ok {
				out[k] = mergeJSON(u, o)
				continue
			}
		}
		out[k] = v
	}
	return out
}

func dropNulls(m map[string]any) {
	for k, v := range m {
		switch x := v.(type) {
		case nil:
			delete(m, k)
		case map[string]any:
			dropNulls(x)
		}
	}
}

// flatten records who set each leaf key under prefix; a list and an empty object are leaves.
func flatten(prefix string, m map[string]any, who string, into map[string]string) {
	for k, v := range m {
		key := k
		if prefix != "" {
			key = prefix + "." + k
		}
		if sub, ok := v.(map[string]any); ok && len(sub) > 0 {
			flatten(key, sub, who, into)
			continue
		}
		into[key] = who
	}
}

func decodeStrict(data []byte, into any) error {
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		var syntax *json.SyntaxError
		var typeErr *json.UnmarshalTypeError
		switch {
		case errors.As(err, &syntax):
			return fmt.Errorf("%w (line %d)", err, lineOf(data, syntax.Offset))
		case errors.As(err, &typeErr):
			return fmt.Errorf("%s: expected %s, got %s (line %d)", typeErr.Field, typeErr.Type, typeErr.Value, lineOf(data, typeErr.Offset))
		}
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("unexpected data after the config object")
	}
	return nil
}

func lineOf(data []byte, offset int64) int {
	if offset > int64(len(data)) {
		offset = int64(len(data))
	}
	return bytes.Count(data[:offset], []byte("\n")) + 1
}

func expandHome(p, home string) string {
	switch {
	case p == "~":
		return home
	case strings.HasPrefix(p, "~/"):
		return filepath.Join(home, p[2:])
	}
	return p
}

func validateGlobal(g Global) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	if g.Defaults.Harness == "" {
		add("defaults.harness: required")
	}
	if g.Defaults.TicketSource == "" {
		add("defaults.ticket_source: required")
	}
	if !contains(terminals, g.Defaults.TerminalBackend) {
		add("defaults.terminal_backend: %q is not supported (want %s)", g.Defaults.TerminalBackend, strings.Join(terminals, " or "))
	}
	if !contains(summarizers, g.Summarizer.Provider) {
		add("summarizer.provider: %q is not supported (want %s)", g.Summarizer.Provider, strings.Join(summarizers, ", "))
	}
	if u := g.Jira.BaseURL; u != "" {
		if parsed, err := url.Parse(u); err != nil || parsed.Host == "" || (parsed.Scheme != "https" && !(parsed.Scheme == "http" && (parsed.Hostname() == "localhost" || parsed.Hostname() == "127.0.0.1"))) {
			add("jira.base_url: %q must be an https URL like https://acme.atlassian.net", u)
		}
	}
	if u := g.GitHub.APIURL; u != "" {
		if parsed, err := url.Parse(u); err != nil || parsed.Host == "" || (parsed.Scheme != "https" && !(parsed.Scheme == "http" && (parsed.Hostname() == "localhost" || parsed.Hostname() == "127.0.0.1"))) {
			add("github.api_url: %q must be an https URL like https://api.github.com", u)
		}
	}
	if g.Summarizer.Provider == "ollama" && strings.TrimSpace(g.Summarizer.Model) == "" {
		add("summarizer.model: required when the provider is ollama (for example \"llama3:8b\")")
	}
	if !branchPrefix.MatchString(g.Defaults.BranchPrefix) {
		add("defaults.branch_prefix: %q must be empty or end with a slash, like \"rig/\" (letters, digits, dots, dashes, underscores)", g.Defaults.BranchPrefix)
	}
	if g.Limits.MaxActiveTickets < 1 {
		add("limits.max_active_tickets: must be at least 1")
	}
	if g.Machine.MaxAgents < 0 {
		add("machine.max_agents: must not be negative (0 or absent is no cap)")
	}
	if g.Machine.MaxMonthUSD < 0 {
		add("machine.max_month_usd: must not be negative (0 or absent is no cap)")
	}
	if g.Sea != "" && !vesselName.MatchString(g.Sea) {
		add("sea: %q is invalid (letters, digits, - and _)", g.Sea)
	}
	if !filepath.IsAbs(g.Paths.Home) {
		add("paths.home: %s must be an absolute path", g.Paths.Home)
	}
	for i, c := range g.Docker.ExtraCACerts {
		if !filepath.IsAbs(c) {
			add("docker.extra_ca_certs[%d]: %s must be an absolute path", i, c)
		}
	}
	for i, p := range g.Defaults.AgentConfig {
		if !filepath.IsAbs(p) {
			add("defaults.agent_config[%d]: %s must be an absolute path", i, p)
		}
	}
	for i, h := range g.Egress.DefaultAllow {
		if !hostPattern.MatchString(h) {
			add("egress.default_allow[%d]: %q is not a hostname or *.suffix pattern", i, h)
		}
	}
	for i, port := range g.Egress.DefaultPorts {
		if port < 1 || port > 65535 {
			add("egress.default_ports[%d]: %d must be between 1 and 65535", i, port)
		}
	}
	if r := g.Docker.PortRange; r.Min < 1024 || r.Max > 65535 || r.Min > r.Max {
		add("docker.port_range: %d-%d must be within 1024-65535 with min <= max", r.Min, r.Max)
	}
	if g.Secrets.KeychainService == "" {
		add("secrets.keychain_service: required")
	}
	if g.Secrets.EnvFile != "" && !filepath.IsAbs(g.Secrets.EnvFile) {
		add("secrets.env_file: %q must be an absolute path", g.Secrets.EnvFile)
	}
	if g.Docker.AgentBase == "" {
		add("docker.agent_base: an image name is required")
	}
	seenPkg := map[string]bool{}
	for i, p := range g.Docker.AgentPackages {
		switch {
		case !ValidPackageName(p):
			add("docker.agent_packages[%d]: %q is not a package name (letters, digits and . + _ : = ~ -, starting with a letter or digit)", i, p)
		case seenPkg[p]:
			add("docker.agent_packages[%d]: %q is listed twice", i, p)
		}
		seenPkg[p] = true
	}
	seenBrowser := map[string]bool{}
	for i, b := range g.Docker.AgentBrowsers {
		switch {
		case !ValidBrowser(b):
			add("docker.agent_browsers[%d]: %q is not a browser rig can fetch (one of %s)", i, b, strings.Join(AgentBrowserChoices, ", "))
		case seenBrowser[b]:
			add("docker.agent_browsers[%d]: %q is listed twice", i, b)
		}
		seenBrowser[b] = true
	}
	if g.Docker.AgentPidsLimit < 1 {
		add("docker.agent_pids_limit: %d must be at least 1", g.Docker.AgentPidsLimit)
	}
	if c := g.Closeout; c.TranscriptsRawDays < 1 || c.TranscriptsKeepDays < c.TranscriptsRawDays || c.BuildCacheKeepGB < 1 {
		add("closeout: transcripts_raw_days (%d) and build_cache_keep_gb (%d) must be at least 1, and transcripts_keep_days (%d) cannot be less than transcripts_raw_days", c.TranscriptsRawDays, c.BuildCacheKeepGB, c.TranscriptsKeepDays)
	}
	if g.Docker.ClaudeVersion == "" {
		add("docker.claude_version: required (use \"latest\" for the newest)")
	}
	return append(problems, validateAuth(g.Auth)...)
}

func validateAuth(a Auth) []string {
	var problems []string
	add := func(format string, args ...any) { problems = append(problems, fmt.Sprintf(format, args...)) }

	names := make([]string, 0, len(a.Profiles))
	for name := range a.Profiles {
		names = append(names, name)
	}
	sort.Strings(names)

	if a.Default != "" {
		if _, ok := a.Profiles[a.Default]; !ok {
			add("auth.default: no profile named %q", a.Default)
		}
	}
	for _, name := range names {
		p := a.Profiles[name]
		prefix := "auth.profiles." + name
		if err := domain.ValidateName(name); err != nil {
			add("%s: %v", prefix, err)
		}
		switch p.Type {
		case "":
			add("%s.type: required", prefix)
		case domain.AuthHostLogin:
			if len(p.Secrets) > 0 {
				add("%s.secrets: host_login profiles use the machine's own login and take no secrets", prefix)
			}
		case domain.AuthOAuthToken, domain.AuthAPIKey, domain.AuthAuthToken:
			if len(p.Secrets) == 0 {
				add("%s.secrets: %s profiles need at least one secret name", prefix, p.Type)
			}
		}
		problems = append(problems, checkSecrets(prefix+".secrets", p.Secrets)...)
		problems = append(problems, checkEnv(prefix+".env", p.Env)...)
	}
	return problems
}

func contains(list []string, v string) bool {
	for _, s := range list {
		if s == v {
			return true
		}
	}
	return false
}
