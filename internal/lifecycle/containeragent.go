package lifecycle

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/git"
	"github.com/charlesrobsampson/rig/internal/harness"
	"github.com/charlesrobsampson/rig/internal/policy"
	"github.com/charlesrobsampson/rig/internal/supervisor"
)

const (
	// Where an agent sees its checkout, the ticket's working files, and its hook events.
	agentWorkDir        = "/work"
	agentTicketDir      = "/rig/ticket"
	agentEventsDir      = "/rig-events"
	agentClaudeDir      = "/rig/claude"
	agentConfigSnapshot = "/rig/agent-config"
	eventsFile          = "events.log"
)

// ticketFiles are the only files of the ticket directory an agent gets: the ones it
// works from and writes to. state.json and ticket.yaml stay on the host.
var ticketFiles = []string{"plan.md", "tasks.md", "manual-tests.md", "contract.md", "pr.md"}

// evidenceDir is the ticket directory's folder for what an agent shows a person.
const evidenceDir = "evidence"

// EventsDir is where a container agent's hooks append their state reports, on the host.
func EventsDir(ticketDir, service string) string {
	return filepath.Dir(supervisor.EventsFile(filepath.Dir(ticketDir), filepath.Base(ticketDir), service))
}

// prepareContainerAgent makes the agent's container and returns the command that runs
// the agent inside it. The container holds exactly: the service's checkout (read-write),
// for a clone the main repository's object store (read-only, at its real path, because
// the clone reads it through alternates), the ticket's working files, and a directory
// for hook events, and the agent configuration snapshot (read-only). It joins the ticket's network. No git credentials, no Docker socket,
// no other branches.
func (m *Manager) prepareContainerAgent(ctx context.Context, l loaded, svc domain.Service, eff policy.Effective, co api.CheckoutInfo, net *api.NetworkInfo, extraEnv map[string]string) (agentLaunch, error) {
	h, req, err := m.agentRequest(l, svc, eff)
	if err != nil {
		return agentLaunch{}, err
	}

	base := m.opts.Global.Docker.AgentBase
	if base == "" {
		base = "debian:bookworm-slim"
	}
	// The reviewer and the tester are a reviewed ticket's other agents.
	reviewed := (svc.Name == domain.ReviewerService || svc.Name == domain.TesterService) && l.ticket.Review != nil
	if runsInDocker(svc) {
		toolchain := svc.Name
		if reviewed {
			toolchain = l.ticket.Review.Of // the reviewer uses the reviewed service's image
		}
		var err error
		if base, err = m.serviceImage(ctx, l.id, toolchain); err != nil { // the service's own toolchain
			return agentLaunch{}, err
		}
	}
	image, _, err := m.agentImages.Ensure(ctx, base)
	if err != nil {
		return agentLaunch{}, err
	}

	mounts := []docker.Mount{{Source: co.Path, Target: agentWorkDir}}
	if co.Kind == domain.CheckoutClone {
		checkout, err := git.Open(ctx, git.Spec{Repo: svc.Repo, Branch: svc.Branch, Path: co.Path, Kind: co.Kind})
		if err != nil {
			return agentLaunch{}, fmt.Errorf("open the checkout: %w", err)
		}
		if om, ok := checkout.(git.ObjectsMounter); ok {
			objects, err := om.ObjectsMounts()
			if err != nil {
				return agentLaunch{}, fmt.Errorf("find the repository's objects: %w", err)
			}
			for _, o := range objects {
				mounts = append(mounts, docker.Mount{Source: o.Source, Target: o.Target, ReadOnly: true})
			}
		}
	}
	for _, name := range ticketFiles {
		if info, err := os.Stat(filepath.Join(l.dir, name)); err == nil && info.Mode().IsRegular() {
			// The reviewer and the tester read the coder's ticket files; only the coder writes them.
			mounts = append(mounts, docker.Mount{Source: filepath.Join(l.dir, name), Target: agentTicketDir + "/" + name, ReadOnly: reviewed})
		}
	}
	// The folder the coder leaves screenshots and logs in for a person to read. rig makes it
	// on the host, so it belongs to the user the container runs as; Docker would make a
	// missing mount source's parent root-owned. The tester writes there too; the reviewer reads it only.
	evidence := filepath.Join(l.dir, evidenceDir)
	if err := os.MkdirAll(evidence, 0o755); err != nil {
		return agentLaunch{}, fmt.Errorf("prepare the evidence directory: %w", err)
	}
	mounts = append(mounts, docker.Mount{Source: evidence, Target: agentTicketDir + "/" + evidenceDir,
		ReadOnly: reviewed && svc.Name == domain.ReviewerService})
	events := EventsDir(l.dir, svc.Name)
	if err := os.MkdirAll(events, 0o700); err != nil {
		return agentLaunch{}, fmt.Errorf("prepare the events directory: %w", err)
	}
	mounts = append(mounts, docker.Mount{Source: events, Target: agentEventsDir})
	// The agent's own Claude configuration, on the host so it outlives the container.
	configDir := agentConfigDir(l.dir, svc.Name)
	snapshot := agentSnapshotDir(l.dir, svc.Name)
	cfg := harness.Config{Trusted: []string{agentWorkDir, agentTicketDir}, Templates: eff.AgentConfig, Snapshot: snapshot, SnapshotSeen: agentConfigSnapshot, Secrets: req.Secrets}
	if err := h.PrepareConfig(configDir, cfg); err != nil {
		return agentLaunch{}, err
	}
	mounts = append(mounts, docker.Mount{Source: configDir, Target: agentClaudeDir})
	// Read-only, so the agent cannot change the configuration it is held to.
	if len(eff.AgentConfig) > 0 {
		mounts = append(mounts, docker.Mount{Source: snapshot, Target: agentConfigSnapshot, ReadOnly: true})
	}

	name := m.agentName(l.ticket, svc.Name)
	id, name, err := m.agentContainer(ctx, l.id, svc.Name, docker.ContainerSpec{
		Name: name, Image: image, Command: []string{"sleep", "infinity"},
		Labels: m.labels(l, svc.Name, AgentRole(svc.Name)), WorkDir: agentWorkDir,
		User:   fmt.Sprintf("%d:%d", os.Getuid(), os.Getgid()),
		Mounts: mounts, Network: net.Name, TTY: true, Stdin: true,
		// An init as process 1 reaps orphaned children; `sleep infinity` never does.
		Init: true, PidsLimit: m.opts.Global.Docker.AgentPidsLimit,
		Env: m.gitIdentity(ctx, svc.Repo),
	})
	if err != nil {
		return agentLaunch{}, err
	}

	req.Dir, req.AgentTicketDir, req.ConfigDir = agentWorkDir, agentTicketDir, agentClaudeDir
	// Hooks inside the container cannot reach the daemon; they append to a file the
	// daemon watches (docs/spikes/04-agent-container.md §5).
	req.HookCommand = containerHookCommand(agentEventsDir + "/" + eventsFile)
	req.CostCommand = containerCostCommand(agentEventsDir + "/" + eventsFile)
	launch, err := h.Command(req)
	if err != nil {
		return agentLaunch{}, err
	}

	// The pane runs `docker exec -it`; the agent's environment travels in the docker
	// process's own environment (`--env NAME`), so secrets never appear on a command line.
	command := []string{"docker", "exec", "-it", "--workdir", agentWorkDir}
	merged := map[string]string{}
	for k, v := range launch.Env {
		merged[k] = v
	}
	for k, v := range extraEnv {
		merged[k] = v
	}
	for _, k := range sortedEnvKeys(merged) {
		command = append(command, "--env", k)
	}
	command = append(append(command, id), launch.Command...)
	env := map[string]string{}
	for k, v := range launch.Env {
		env[k] = v
	}
	for k, v := range extraEnv { // the proxy settings: the only way out of an internal network
		env[k] = v
	}
	for _, k := range []string{"DOCKER_HOST", "DOCKER_CONTEXT"} { // so the pane's docker finds the same daemon
		if v := os.Getenv(k); v != "" {
			env[k] = v
		}
	}
	return agentLaunch{command: command, env: env, dir: co.Path, containerName: name, containerID: id}, nil
}

// agentContainer returns the id of the agent's running container: an existing one is
// kept (found by its labels, whatever its name), a stopped one is replaced (its image
// or mounts may have changed), and so is a running one made without the init or with another process limit than the spec asks
// for (a container from before rig reaped processes). The checkout is a host mount, so
// replacing the container keeps the agent's files.
func (m *Manager) agentContainer(ctx context.Context, ticket, service string, spec docker.ContainerSpec) (id, name string, err error) {
	if existing, ok, err := m.findContainer(ctx, ticket, spec.Labels[docker.LabelRole], service); err != nil {
		return "", "", fmt.Errorf("look for the agent container: %w", err)
	} else if ok {
		if existing.State == docker.StateRunning && existing.Init == spec.Init && existing.PidsLimit == spec.PidsLimit {
			return existing.ID, existing.Name, nil
		}
		if err := m.opts.Docker.RemoveContainer(ctx, existing.ID, true); err != nil {
			return "", "", fmt.Errorf("replace the agent container: %w", err)
		}
	}
	created, err := m.opts.Docker.CreateContainer(ctx, spec)
	if err != nil {
		return "", "", fmt.Errorf("create the agent container: %w", err)
	}
	if err := m.opts.Docker.StartContainer(ctx, created.ID); err != nil {
		m.opts.Docker.RemoveContainer(context.WithoutCancel(ctx), created.ID, true)
		return "", "", fmt.Errorf("start the agent container: %w", err)
	}
	return created.ID, created.Name, nil
}

// gitIdentity gives the agent's commits an author: the one the repository is already
// configured with, else a neutral one. Nothing else of the host's git config goes in.
func (m *Manager) gitIdentity(ctx context.Context, repo string) map[string]string {
	get := func(key, fallback string) string {
		if out, err := git.Trusted().Run(ctx, repo, "config", "--get", key); err == nil && strings.TrimSpace(out) != "" {
			return strings.TrimSpace(out)
		}
		return fallback
	}
	name, email := get("user.name", "rig agent"), get("user.email", "rig-agent@localhost")
	return map[string]string{"GIT_AUTHOR_NAME": name, "GIT_AUTHOR_EMAIL": email, "GIT_COMMITTER_NAME": name, "GIT_COMMITTER_EMAIL": email}
}

func sortedEnvKeys(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for k := range env {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// removeAgentContainers removes the ticket's agent containers. Already-gone ones are
// fine; an unreachable Docker is an error unless force (the checkout must not be
// removed under an agent that may still be running). Every failure is reported.
func (m *Manager) removeAgentContainers(ctx context.Context, id string, t domain.Ticket, force bool) error {
	if m.opts.Docker == nil {
		return nil
	}
	var failures []error
	for _, svc := range agentServices(t) {
		err := m.removeContainers(ctx, id, AgentRole(svc.Name), svc.Name)
		switch {
		case err == nil, errors.Is(err, docker.ErrNotFound), force:
		default:
			failures = append(failures, dockerError(fmt.Sprintf("agent of %s: remove its container", svc.Name), err))
		}
	}
	return errors.Join(failures...)
}

// containerHookCommand is what a container agent's hooks run, with the state word or
// record as the next argument: it appends that argument to the events file as one
// line. printf, not echo: the container's sh may expand backslashes in echo, which would
// break a JSON record.
func containerHookCommand(eventsPath string) string {
	return `sh -c 'printf "%s\n" "$1" >> ` + eventsPath + `' rig-event`
}

// containerCostCommand is the status line command of a container agent. The agent cannot
// reach the daemon and has no rig binary, so it appends "cost <usd>" to the events file
// the supervisor reads, pulling the number out of Claude Code's status JSON with sed. It
// prints nothing and writes nothing when the status has no cost.
func containerCostCommand(eventsPath string) string {
	// the group adds the final newline tr removed, so sed's output is a complete line on
	// every sed (some keep a missing final newline missing, and the supervisor only reads
	// complete lines)
	return `sh -c '{ tr -d "\n"; echo; } | sed -n "s/.*\"total_cost_usd\": *\([0-9.eE+-][0-9.eE+-]*\).*/cost \1/p" >> ` + eventsPath + `' rig-cost`
}

// AgentImage says whether the agent image for the default base exists with the extra
// packages docker.agent_packages names; nil when there is no Docker to ask.
func (m *Manager) AgentImage(ctx context.Context) *api.AgentImageStatus {
	if m.agentImages == nil {
		return nil
	}
	base := m.opts.Global.Docker.AgentBase
	st := &api.AgentImageStatus{Base: base, Packages: append([]string{}, m.opts.Global.Docker.AgentPackages...)}
	if len(m.opts.Global.Docker.AgentBrowsers) > 0 {
		st.Browsers = append([]string{}, m.opts.Global.Docker.AgentBrowsers...)
	}
	info, err := m.agentImages.Status(ctx, base)
	if err != nil {
		st.Error = err.Error()
		return st
	}
	st.Tag, st.Built, st.Packages = info.Tag, info.Built, append([]string{}, info.Packages...)
	if len(info.Browsers) > 0 {
		st.Browsers = append([]string{}, info.Browsers...)
	}
	return st
}
