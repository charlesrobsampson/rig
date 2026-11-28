//go:build docker

package lifecycle_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/config"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/docker/dockercli"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/lifecycle"
	"github.com/charlesrobsampson/rig/internal/terminal"
	"github.com/charlesrobsampson/rig/internal/testkit"
)

// The real-Docker counterpart of
// TestStartRecreatesARunningContainerWithoutInitOrWithAnotherLimitAndKeepsTheCheckout.
// Starting builds the agent image on the first run (it needs network access), so the
// test skips unless Docker answers and the agent base image is local
// (RIG_DOCKER_TEST_AGENT_BASE, default debian:bookworm-slim).
func TestStartOnARealContainerWithoutInitRecreatesItAndKeepsTheCheckout(t *testing.T) {
	dk := dockercli.New(dockercli.Options{})
	if err := dk.Ping(ctx); err != nil {
		t.Skipf("Docker is not available: %v", err)
	}
	base := os.Getenv("RIG_DOCKER_TEST_AGENT_BASE")
	if base == "" {
		base = "debian:bookworm-slim"
	}
	if ok, _ := dk.ImageExists(ctx, base); !ok {
		t.Skipf("image %s is not present locally (set RIG_DOCKER_TEST_AGENT_BASE or docker pull it)", base)
	}

	f := newFixture(t, domain.SandboxContainer)
	term := testkit.NewFakeTerminal()
	f.lc = lifecycle.New(lifecycle.Options{
		Dir: f.dir, States: f.states, Bus: f.bus, Docker: dk, Backend: term, BackendName: "fake", EgressBinary: fakeProxyBinary,
		HealthProbe: func(context.Context, string) bool { return true },
		Global: config.Global{Defaults: config.Defaults{Sandbox: domain.SandboxContainer, NetworkMode: domain.NetworkBridge, BranchPrefix: "rig/"},
			Docker: config.Docker{AgentBase: base, ClaudeVersion: "latest", AgentPidsLimit: 4096}},
		ServiceStartTimeout: 60 * time.Second, HealthPoll: 50 * time.Millisecond, Settle: 20 * time.Millisecond,
	})
	id := "rigt-init-" + strconv.Itoa(os.Getpid())
	f.create(id, testkit.NewRepo(t))
	name := lifecycle.AgentContainerName("default", id, domain.Ticket{ID: id, Services: []domain.Service{{Name: "svc1"}}}, "svc1")
	oldName := "rig-" + id + "-svc1-agent" // what rig called it before R149
	t.Cleanup(func() {
		f.lc.Stop(ctx, api.TicketStopParams{ID: id, Force: true})
		dk.RemoveContainer(ctx, name, true)
		dk.RemoveContainer(ctx, oldName, true)
	})

	// The first start builds the agent image; offline that fails, which is a missing
	// prerequisite and not a bug in what is tested.
	res, err := f.start(id, domain.SandboxContainer)
	if err != nil {
		t.Skipf("the first start failed (the agent image needs network access to build): %v", err)
	}
	checkout := res.Checkouts[0].Path
	scratch := filepath.Join(checkout, "uncommitted.txt")
	if err := os.WriteFile(scratch, []byte("work in progress"), 0o644); err != nil {
		t.Fatal(err)
	}

	// A container made without --init has no Init key in its HostConfig, so decode the
	// whole thing rather than naming the key in a template. The result reads
	// "<id> <init> <pids limit> <running>".
	inspect := func(name string) string {
		out, err := exec.Command("docker", "inspect", "--format", "{{json .}}", name).CombinedOutput()
		if err != nil {
			t.Fatalf("docker inspect: %v: %s", err, out)
		}
		var c struct {
			ID         string
			HostConfig struct {
				Init      *bool
				PidsLimit *int64
			}
			State struct{ Running bool }
		}
		if err := json.Unmarshal(out, &c); err != nil {
			t.Fatalf("docker inspect output: %v: %s", err, out)
		}
		var limit int64
		if c.HostConfig.PidsLimit != nil {
			limit = *c.HostConfig.PidsLimit
		}
		return fmt.Sprintf("%s %v %d %v", c.ID, c.HostConfig.Init != nil && *c.HostConfig.Init, limit, c.State.Running)
	}
	if got := inspect(name); !strings.HasSuffix(got, " true 4096 true") {
		t.Fatalf("a container rig creates: %q, want init true and limit 4096", got)
	}

	// Make it look like a container from before rig used an init.
	old, err := dk.InspectContainer(ctx, name)
	if err != nil {
		t.Fatal(err)
	}
	if err := dk.RemoveContainer(ctx, name, true); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{}
	for k, v := range old.Labels { // as rig labelled it then: role agent, no vessel, title or phase
		if k != "rig.vessel" && k != "rig.title" && k != "rig.phase" {
			labels[k] = v
		}
	}
	labels["rig.role"] = "agent"
	legacy, err := dk.CreateContainer(ctx, docker.ContainerSpec{Name: oldName, Image: old.Image, Labels: labels,
		Mounts: old.Mounts, Command: []string{"sleep", "infinity"}})
	if err != nil {
		t.Fatal(err)
	}
	if err := dk.StartContainer(ctx, legacy.ID); err != nil {
		t.Fatal(err)
	}
	if got := inspect(oldName); !strings.Contains(got, " false ") {
		t.Fatalf("the legacy container: %q, want no init", got)
	}
	term.Exit(terminal.PaneID(res.Agents[0].PaneID), 0)

	again := f.mustStart(id, domain.SandboxContainer).Agents[0]
	got := inspect(name)
	if !again.Launched || strings.HasPrefix(got, legacy.ID) || !strings.HasSuffix(got, " true 4096 true") {
		t.Errorf("agent %+v, container %s -> %q: want a new running container with an init and the limit", again, legacy.ID, got)
	}
	if b, err := os.ReadFile(scratch); err != nil || string(b) != "work in progress" {
		t.Errorf("the checkout's uncommitted file after recreate: %q, %v", b, err)
	}
}
