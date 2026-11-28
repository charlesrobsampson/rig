package psview_test

import (
	"context"
	"testing"
	"time"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/psview"
	"github.com/charlesrobsampson/rig/internal/testkit"
)

var ctx = context.Background()

func make_(t *testing.T, dk *testkit.FakeDocker, name string, start bool, labels map[string]string) {
	t.Helper()
	c, err := dk.CreateContainer(ctx, docker.ContainerSpec{Name: name, Image: "img", Labels: labels})
	if err != nil {
		t.Fatal(err)
	}
	if start {
		if err := dk.StartContainer(ctx, c.ID); err != nil {
			t.Fatal(err)
		}
	}
}

func TestRowsCombineLabelsDockerAndTicketState(t *testing.T) {
	dk := testkit.NewFakeDocker()
	dk.AddImage("img")
	make_(t, dk, "rig-acme-demo-coder-api", true, map[string]string{"rig.vessel": "acme", "rig.ticket": "demo", "rig.role": "coder", "rig.service": "api", "rig.title": "old title", "rig.phase": "plan"})
	make_(t, dk, "rig-acme-demo-reviewer", false, map[string]string{"rig.vessel": "acme", "rig.ticket": "demo", "rig.role": "reviewer", "rig.service": "review"})
	make_(t, dk, "rig-demo-api-agent", true, map[string]string{"rig.ticket": "demo", "rig.role": "agent", "rig.service": "review"}) // before R149
	make_(t, dk, "rig-demo-proxy", true, map[string]string{"rig.ticket": "demo", "rig.role": "proxy"})
	make_(t, dk, "rig-acme-demo-svc-api", true, map[string]string{"rig.vessel": "acme", "rig.ticket": "demo", "rig.role": "service", "rig.service": "api"})
	dk.SetPids("rig-acme-demo-coder-api", 12)
	dk.SetStats("rig-acme-demo-coder-api", docker.ContainerStats{MemBytes: 150 << 20})
	cost := 1.25
	tickets := []api.TicketSummary{{ID: "demo", Title: "New title", Phase: domain.PhaseImplement,
		Services: []api.ServiceSummary{{Name: "api", AgentState: domain.AgentWorking, CostUSD: &cost}}}}

	rows, err := psview.Build(ctx, dk, "acme", tickets, time.Unix(1_700_000_000, 0).Add(90*time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	byName := map[string]api.PsRow{}
	for _, r := range rows {
		byName[r.Container] = r
	}
	if len(rows) != 5 {
		t.Fatalf("%d rows: %+v", len(rows), rows)
	}
	c := byName["rig-acme-demo-coder-api"]
	if c.Vessel != "acme" || c.Role != "coder" || c.Title != "New title" || c.Phase != "implement" || c.Agent != "working" ||
		c.Pids == nil || *c.Pids != 12 || *c.MemBytes != 150<<20 || *c.CostUSD != 1.25 || *c.UpSeconds != 5400 {
		t.Errorf("coder = %+v", c)
	}
	if r := byName["rig-acme-demo-reviewer"]; r.Role != "reviewer" || r.Agent != "exited" || r.Pids != nil || r.UpSeconds != nil {
		t.Errorf("a container that is not running = %+v", r)
	}
	if r := byName["rig-demo-api-agent"]; r.Role != "reviewer" || r.Vessel != "acme" {
		t.Errorf("an old agent of the review service = %+v", r)
	}
	if r := byName["rig-demo-proxy"]; r.Role != "egress" || r.Agent != "" {
		t.Errorf("an old proxy = %+v", r)
	}
	if r := byName["rig-acme-demo-svc-api"]; r.Role != "service" || r.Agent != "" {
		t.Errorf("service = %+v", r)
	}
}

func TestAContainerOfAnUnknownTicketKeepsItsLabels(t *testing.T) {
	dk := testkit.NewFakeDocker()
	dk.AddImage("img")
	make_(t, dk, "rig-acme-x-coder", true, map[string]string{"rig.vessel": "acme", "rig.ticket": "x", "rig.role": "coder", "rig.service": "api", "rig.title": "Kept", "rig.phase": "test"})
	rows, _ := psview.Build(ctx, dk, "acme", nil, time.Now())
	if len(rows) != 1 || rows[0].Title != "Kept" || rows[0].Phase != "test" || rows[0].Agent != "-" {
		t.Errorf("rows = %+v", rows)
	}
}

func TestUptimeIsMeasuredOnDockersClockWhenItHasOne(t *testing.T) {
	started := time.Unix(1_700_000_000, 0).UTC() // what the fake gives a started container
	dk := testkit.NewFakeDocker()
	dk.AddImage("img")
	make_(t, dk, "rig-a-x-coder", true, map[string]string{"rig.ticket": "x", "rig.role": "coder", "rig.service": "api"})
	up := func() int64 {
		rows, err := psview.Build(ctx, dk, "a", nil, started.Add(-time.Hour)) // the host clock is an hour behind
		if err != nil || len(rows) != 1 || rows[0].UpSeconds == nil {
			t.Fatalf("rows = %+v, %v", rows, err)
		}
		return *rows[0].UpSeconds
	}
	if got := up(); got != 0 { // no Docker clock: the injected one, which is before the start
		t.Errorf("up = %d, want 0 (clamped) on the injected clock", got)
	}
	dk.SetTime(started.Add(7 * time.Minute))
	if got := up(); got != 420 {
		t.Errorf("up = %d, want 420 on Docker's clock", got)
	}
}
