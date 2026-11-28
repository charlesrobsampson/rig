//go:build docker

package agentimage_test

import (
	"context"
	"testing"

	"github.com/charlesrobsampson/rig/internal/agentimage"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/docker/dockercli"
)

func TestAgentContainerHasTmux30OrNewer(t *testing.T) {
	ctx := context.Background()
	c := dockercli.New(dockercli.Options{})
	if err := c.Ping(ctx); err != nil {
		t.Skipf("Docker is not available: %v", err)
	}
	const base = "debian:bookworm-slim"
	if ok, _ := c.ImageExists(ctx, base); !ok {
		t.Skipf("%s is not present locally", base)
	}
	image, _, err := agentimage.New(c, "", nil).Ensure(ctx, base)
	if err != nil {
		t.Fatal(err)
	}
	info, err := c.CreateContainer(ctx, docker.ContainerSpec{Name: "rig-test-tmux-version", Image: image, Command: []string{"sleep", "60"}})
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
	if !agentimage.TmuxAtLeast30(res.Output) {
		t.Errorf("tmux -V = %q, want 3.0 or newer", res.Output)
	}
}
