package lifecycle_test

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/lifecycle"
	"github.com/charlesrobsampson/rig/internal/terminal"
	"github.com/charlesrobsampson/rig/internal/testkit"
)

func names(dk *testkit.FakeDocker) []string {
	list, _ := dk.ListContainers(ctx, nil)
	var out []string
	for _, c := range list {
		out = append(out, c.Name)
	}
	return out
}

func TestAnAgentContainerIsNamedByVesselTicketAndRole(t *testing.T) {
	t.Parallel()
	one := domain.Ticket{ID: "j66", Services: []domain.Service{{Name: "jybe"}}}
	two := domain.Ticket{ID: "j66", Services: []domain.Service{{Name: "api"}, {Name: "web"}}}
	for _, tt := range []struct {
		t       domain.Ticket
		service string
		want    string
	}{
		{one, "jybe", "rig-acme-j66-coder"},
		{two, "api", "rig-acme-j66-coder-api"},
		{two, "web", "rig-acme-j66-coder-web"},
		{one, domain.ReviewerService, "rig-acme-j66-reviewer"},
		{two, domain.TesterService, "rig-acme-j66-tester"},
	} {
		if got := lifecycle.AgentContainerName("acme", tt.t.ID, tt.t, tt.service); got != tt.want {
			t.Errorf("%s: name = %q, want %q", tt.service, got, tt.want)
		}
	}
	if got := lifecycle.ServiceContainerName("acme", "j66", "api"); got != "rig-acme-j66-svc-api" {
		t.Errorf("service container = %q", got)
	}
	if got := lifecycle.DependencyName("acme", "j66", "db"); got != "rig-acme-j66-dep-db" {
		t.Errorf("dependency = %q", got)
	}
	if got := lifecycle.ProxyName("acme", "j66"); got != "rig-acme-j66-egress" {
		t.Errorf("proxy = %q", got)
	}
}

func TestContainersCarryTheNamesAndLabelsDockerPsShows(t *testing.T) {
	t.Parallel()
	f, dk, _ := agentsFixture(t, func(o *lifecycle.Options) { o.Vessel = "acme" })
	f.create("demo", testkit.NewRepo(t), testkit.NewRepo(t))
	f.mustStart("demo", domain.SandboxContainer)
	got := strings.Join(names(dk), " ")
	if got != "rig-acme-demo-coder-svc1 rig-acme-demo-coder-svc2" {
		t.Errorf("a two-service ticket's containers = %s", got)
	}
	c, err := dk.InspectContainer(ctx, "rig-acme-demo-coder-svc2")
	if err != nil {
		t.Fatal(err)
	}
	for k, want := range map[string]string{"rig.vessel": "acme", "rig.ticket": "demo", "rig.role": "coder", "rig.service": "svc2", "rig.title": "T demo", "rig.phase": "plan"} {
		if c.Labels[k] != want {
			t.Errorf("label %s = %q, want %q", k, c.Labels[k], want)
		}
	}
}

func TestAOneServiceTicketsAgentHasNoServiceInItsName(t *testing.T) {
	t.Parallel()
	f, dk, _ := agentsFixture(t, nil)
	f.create("demo", testkit.NewRepo(t))
	f.mustStart("demo", domain.SandboxContainer)
	if got := strings.Join(names(dk), " "); got != "rig-default-demo-coder" {
		t.Errorf("containers = %s", got)
	}
}

func TestTheTitleLabelIsCutAtSixtyCharacters(t *testing.T) {
	t.Parallel()
	f, dk, _ := agentsFixture(t, nil)
	long := strings.Repeat("é", 59) + "abcdef"
	repo := testkit.NewRepo(t)
	if _, err := f.creator.Create(ctx, api.TicketNewParams{ID: "demo", Title: long, Services: []api.ServiceSpec{{Name: "svc1", Repo: repo.Dir}}}); err != nil {
		t.Fatal(err)
	}
	f.mustStart("demo", domain.SandboxContainer)
	c, _ := dk.InspectContainer(ctx, "rig-default-demo-coder")
	if got := c.Labels["rig.title"]; got != strings.Repeat("é", 59)+"a" {
		t.Errorf("rig.title = %q, want the first 60 characters", got)
	}
}

// legacyAgent makes the agent container as rig made it before R149.
func legacyAgent(t *testing.T, dk *testkit.FakeDocker, current string, init bool) docker.ContainerInfo {
	t.Helper()
	cur, err := dk.InspectContainer(ctx, current)
	if err != nil {
		t.Fatal(err)
	}
	if err := dk.RemoveContainer(ctx, cur.ID, true); err != nil {
		t.Fatal(err)
	}
	labels := map[string]string{"rig.ticket": "demo", "rig.service": "svc1", "rig.role": "agent", "rig.home": cur.Labels["rig.home"]}
	old, err := dk.CreateContainer(ctx, docker.ContainerSpec{Name: "rig-demo-svc1-agent", Image: cur.Image, Labels: labels,
		Mounts: cur.Mounts, Command: []string{"sleep", "infinity"}, Init: init})
	if err != nil {
		t.Fatal(err)
	}
	if err := dk.StartContainer(ctx, old.ID); err != nil {
		t.Fatal(err)
	}
	return old
}

func TestAnOldNamedAgentContainerIsFoundByLabelsAndRenamedWhenRecreated(t *testing.T) {
	t.Parallel()
	f, dk, term := agentsFixture(t, func(o *lifecycle.Options) { o.Global.Docker.AgentPidsLimit = 4096 })
	f.create("demo", testkit.NewRepo(t))
	res := f.mustStart("demo", domain.SandboxContainer)
	old := legacyAgent(t, dk, "rig-default-demo-coder", false) // no init: start recreates it
	term.Exit(terminal.PaneID(res.Agents[0].PaneID), 0)
	f.mustStart("demo", domain.SandboxContainer)
	if got := strings.Join(names(dk), " "); got != "rig-default-demo-coder" {
		t.Errorf("containers = %s, want only the recreated one under the new name", got)
	}
	if c, _ := dk.InspectContainer(ctx, "rig-default-demo-coder"); c.ID == old.ID || c.Labels["rig.role"] != "coder" {
		t.Errorf("container %+v: want a new one with role coder", c)
	}
}

func TestAnOldNamedAgentContainerThatIsFineIsKeptNotDuplicated(t *testing.T) {
	t.Parallel()
	f, dk, term := agentsFixture(t, nil)
	f.create("demo", testkit.NewRepo(t))
	res := f.mustStart("demo", domain.SandboxContainer)
	old := legacyAgent(t, dk, "rig-default-demo-coder", true)
	term.Exit(terminal.PaneID(res.Agents[0].PaneID), 0)
	f.mustStart("demo", domain.SandboxContainer)
	if got := strings.Join(names(dk), " "); got != "rig-demo-svc1-agent" {
		t.Errorf("containers = %s, want the old one kept (it is found by its labels)", got)
	}
	f.mustStop("demo", false, false)
	if left := names(dk); len(left) != 0 {
		t.Errorf("stop left %v (old %s)", left, old.Name)
	}
}

// Nothing rig runs finds a container by its name: with a Docker that knows containers
// only by id, a ticket with a service, a dependency and a proxy still starts, restarts,
// shows its logs and stops.
func TestNoLookupIsByName(t *testing.T) {
	t.Parallel()
	f, dk, _ := internalFixture(t, nil)
	dk.IDsOnly()
	dk.AddImage("postgres:16")
	repo := testkit.NewRepo(t)
	path := f.create("demo", repo)
	withService(t, path, repo, true, "build: {dockerfile: Dockerfile}\n      internal_port: 8080")
	addDeps(t, path, "dependencies:\n  - name: db\n    image: postgres:16\n")
	f.mustStart("demo", domain.SandboxContainer)
	f.mustStart("demo", domain.SandboxContainer)
	if got := strings.Join(names(dk), " "); got != "rig-default-demo-coder rig-default-demo-dep-db rig-default-demo-egress rig-default-demo-svc-svc1" {
		t.Fatalf("containers = %s", got)
	}
	dk.Print("rig-default-demo-svc-svc1", "hello")
	for _, service := range []string{"", "svc1", "db", "proxy"} {
		var lines int
		err := f.lc.StreamLogs(ctx, api.LogsParams{Ticket: "demo", Service: service}, func(any) error { lines++; return nil })
		if err != nil {
			t.Errorf("logs of %q: %v", service, err)
		}
		if service == "svc1" && lines != 1 {
			t.Errorf("logs of svc1: %d lines, want 1", lines)
		}
	}
	f.mustStop("demo", false, false)
	if left := names(dk); len(left) != 0 {
		t.Errorf("stop left %v", left)
	}
}

// A second guard beside IDsOnly, for the paths a test does not run: no code that
// manages containers passes a name (a variable called name, or a Name field) to Docker.
func TestNoSourceLooksAContainerUpByName(t *testing.T) {
	t.Parallel()
	bad := regexp.MustCompile(`\.(Inspect|Start|Stop|Remove)Container\(\w+, (name|[\w.]*\.Name)\b|\.(Logs|ContainerPids|ContainerStats|Exec)\(\w+, (name|[\w.]*\.Name)\b`)
	for _, dir := range []string{".", "../egress", "../reconcile", "../docker/network"} {
		files, _ := filepath.Glob(filepath.Join(dir, "*.go"))
		for _, f := range files {
			if strings.HasSuffix(f, "_test.go") {
				continue
			}
			src, err := os.ReadFile(f)
			if err != nil {
				t.Fatal(err)
			}
			for i, line := range strings.Split(string(src), "\n") {
				if bad.MatchString(line) {
					t.Errorf("%s:%d looks a container up by name: %s", f, i+1, strings.TrimSpace(line))
				}
			}
		}
	}
}
