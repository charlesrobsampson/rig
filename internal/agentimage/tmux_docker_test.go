//go:build docker

package agentimage_test

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/charlesrobsampson/rig/internal/agentimage"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/docker/dockercli"
	"github.com/charlesrobsampson/rig/internal/terminal/tmux"
)

func TestAgentContainerHasTmux30OrNewer(t *testing.T) {
	ctx := context.Background()
	c := dockercli.New(dockercli.Options{})
	if err := c.Ping(ctx); err != nil {
		t.Skipf("Docker is not available: %v", err)
	}
	const base = "debian:bookworm-slim"
	// The build pulls the base when it is not local; without a network there is nothing to check.
	image, _, err := agentimage.New(c, "", nil).Ensure(ctx, base)
	if err != nil {
		for _, w := range []string{"no such host", "dial tcp", "i/o timeout", "TLS handshake", "network is unreachable"} {
			if strings.Contains(err.Error(), w) {
				t.Skipf("no network to build the agent image: %v", err)
			}
		}
		t.Fatal(err)
	}
	name := fmt.Sprintf("rig-test-tmux-version-%d", time.Now().UnixNano())
	c.RemoveContainer(ctx, name, true)
	info, err := c.CreateContainer(ctx, docker.ContainerSpec{Name: name, Image: image, Command: []string{"sleep", "60"}})
	if err != nil {
		t.Fatal(err)
	}
	defer c.RemoveContainer(ctx, info.ID, true)
	if err := c.StartContainer(ctx, info.ID); err != nil {
		t.Fatal(err)
	}
	res, err := c.Exec(ctx, info.ID, docker.ExecSpec{Command: []string{"tmux", "-V"}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("tmux -V: %+v, %v", res, err)
	}
	if !tmux.VersionAtLeast(res.Output, 3, 0) {
		t.Errorf("tmux -V = %q, want 3.0 or newer", res.Output)
	}
}
