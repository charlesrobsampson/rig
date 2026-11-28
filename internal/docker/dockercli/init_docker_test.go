//go:build docker

package dockercli_test

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/docker/dockercli"
)

// realDocker skips unless Docker answers and the test image is local.
func realDocker(t *testing.T) (*dockercli.Client, string) {
	t.Helper()
	image := os.Getenv("RIG_DOCKER_TEST_IMAGE")
	if image == "" {
		image = "alpine:3.22"
	}
	c := dockercli.New(dockercli.Options{})
	if err := c.Ping(context.Background()); err != nil {
		t.Skipf("Docker is not available: %v", err)
	}
	if ok, _ := c.ImageExists(context.Background(), image); !ok {
		t.Skipf("image %s is not present locally (set RIG_DOCKER_TEST_IMAGE or docker pull it)", image)
	}
	return c, image
}

// sleeper starts a container running `sleep infinity`, as the agent container does.
func sleeper(t *testing.T, c *dockercli.Client, image, name string, init bool, limit int) docker.ContainerInfo {
	t.Helper()
	ctx := context.Background()
	name = fmt.Sprintf("rigt-%s-%d", name, os.Getpid())
	c.RemoveContainer(ctx, name, true)
	info, err := c.CreateContainer(ctx, docker.ContainerSpec{
		Name: name, Image: image, Command: []string{"sleep", "infinity"},
		Labels: docker.Labels("rigt", "svc", docker.RoleAgent), Init: init, PidsLimit: limit,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.RemoveContainer(context.Background(), info.ID, true) })
	if err := c.StartContainer(ctx, info.ID); err != nil {
		t.Fatal(err)
	}
	return info
}

func TestARealContainerCreatedWithAnInitAndAProcessLimitReportsBoth(t *testing.T) {
	c, image := realDocker(t)
	with := sleeper(t, c, image, "initlimit", true, 512)
	without := sleeper(t, c, image, "plain", false, 0)

	raw := func(id string) string {
		out, err := exec.Command("docker", "inspect", "--format", "{{json .HostConfig.Init}} {{.HostConfig.PidsLimit}}", id).CombinedOutput()
		if err != nil {
			t.Fatalf("docker inspect: %v: %s", err, out)
		}
		return strings.TrimSpace(string(out))
	}
	if got := raw(with.ID); got != "true 512" {
		t.Errorf("docker inspect of a container made with init and a limit: %q, want %q", got, "true 512")
	}
	got, err := c.InspectContainer(context.Background(), with.ID)
	if err != nil {
		t.Fatal(err)
	}
	if !got.Init || got.PidsLimit != 512 {
		t.Errorf("InspectContainer: init=%v limit=%d, want true and 512", got.Init, got.PidsLimit)
	}
	plain, err := c.InspectContainer(context.Background(), without.ID)
	if err != nil {
		t.Fatal(err)
	}
	if plain.Init || plain.PidsLimit != 0 {
		t.Errorf("a plain container reports init=%v limit=%d, want false and none", plain.Init, plain.PidsLimit)
	}
}

// processes lists the container's processes as state and command lines.
func processes(t *testing.T, c *dockercli.Client, id string) (live, zombies int) {
	t.Helper()
	res, err := c.Exec(context.Background(), id, docker.ExecSpec{Command: []string{"ps", "-o", "stat,args"}})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("ps in the container: %v, %+v", err, res)
	}
	for _, line := range strings.Split(res.Output, "\n")[1:] {
		f := strings.Fields(line)
		if len(f) == 0 {
			continue
		}
		switch {
		case strings.HasPrefix(f[0], "Z"):
			zombies++
		case strings.Join(f[1:], " ") == "sleep 0.1":
			live++
		}
	}
	return live, zombies
}

// until polls a condition; the generous deadline only catches a hang.
func until(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("gave up waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func TestAnInitReapsOrphansStartedFromAnExec(t *testing.T) {
	c, image := realDocker(t)
	orphans := docker.ExecSpec{Command: []string{"sh", "-c", "for i in 1 2 3; do (sleep 0.1 &); done"}}
	run := func(t *testing.T, init bool) (zombies int) {
		info := sleeper(t, c, image, fmt.Sprintf("orphans-%v", init), init, 0)
		if res, err := c.Exec(context.Background(), info.ID, orphans); err != nil || res.ExitCode != 0 {
			t.Fatalf("exec: %v, %+v", err, res)
		}
		until(t, "the orphans to finish", func() bool { live, _ := processes(t, c, info.ID); return live == 0 })
		if init {
			until(t, "the init to reap them", func() bool { _, z := processes(t, c, info.ID); return z == 0 })
		}
		_, zombies = processes(t, c, info.ID)
		return zombies
	}
	if z := run(t, true); z != 0 {
		t.Errorf("with an init, %d zombies are left", z)
	}
	// The control: without an init the same orphans stay as zombies, so the check can see the bug.
	if z := run(t, false); z == 0 {
		t.Errorf("without an init no zombie was left; the test cannot tell the difference")
	}
}
