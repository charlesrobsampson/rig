package main

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/testkit"
)

// psEnv starts a ticket whose agent runs in a container, with that container's stats
// set, and returns deps whose clock is 90 minutes after the container started.
func psEnv(t *testing.T) (deps, *testkit.FakeDocker) {
	t.Helper()
	_, d, repo, _, dk := newEnvFull(t)
	newTicket(t, d, "demo", repo)
	if _, stderr, code := rig(t, d, "start", "demo"); code != 0 {
		t.Fatalf("start: %q", stderr)
	}
	dk.SetStats("rig-default-demo-coder", docker.ContainerStats{MemBytes: 150 << 20})
	dk.SetPids("rig-default-demo-coder", 12)
	shown := d
	shown.clock = testkit.NewFakeClock(time.Unix(1_700_000_000, 0).Add(90 * time.Minute))
	return shown, dk
}

func TestPsListsThisVesselsContainersWithTheirLabelsAndStats(t *testing.T) {
	d, _ := psEnv(t)
	stdout, stderr, code := rig(t, d, "ps")
	if code != 0 {
		t.Fatalf("ps: %d %q", code, stderr)
	}
	lines := strings.Split(strings.TrimSpace(stdout), "\n")
	if len(lines) != 2 {
		t.Fatalf("ps:\n%s", stdout)
	}
	for _, h := range []string{"VESSEL", "TICKET", "ROLE", "TITLE", "PHASE", "AGENT", "PIDS", "MEM", "COST", "UP"} {
		if !strings.Contains(lines[0], h) {
			t.Errorf("header lacks %s: %q", h, lines[0])
		}
	}
	row := strings.Fields(lines[1])
	if row[0] != "default" || row[1] != "demo" || row[2] != "coder" || !strings.Contains(lines[1], "plan") || !strings.Contains(lines[1], "12") || !strings.Contains(lines[1], "150MiB") || !strings.Contains(lines[1], "1h30m") {
		t.Errorf("row = %q", lines[1])
	}
}

func TestPsJSON(t *testing.T) {
	d, _ := psEnv(t)
	stdout, _, code := rig(t, d, "ps", "--json")
	var rows []psRow
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil || code != 0 || len(rows) != 1 {
		t.Fatalf("ps --json: %v %d\n%s", err, code, stdout)
	}
	r := rows[0]
	if r.Vessel != "default" || r.Ticket != "demo" || r.Role != "coder" || r.Service != "svc1" || r.Title != "Ticket demo" || r.Phase != "plan" ||
		r.Container != "rig-default-demo-coder" || r.State != "running" || r.Pids == nil || *r.Pids != 12 || r.MemBytes == nil || *r.MemBytes != 150<<20 || r.UpSeconds == nil || *r.UpSeconds != 5400 {
		t.Errorf("row = %+v", r)
	}
	if r.Agent == "" || r.Agent == "exited" {
		t.Errorf("agent = %q, want the agent's state", r.Agent)
	}
}

func TestPsAllIncludesOtherVesselsAndLegacyContainersAndAnExitedAgent(t *testing.T) {
	d, dk := psEnv(t)
	ctx := t.Context()
	mk := func(name string, labels map[string]string) {
		c, err := dk.CreateContainer(ctx, docker.ContainerSpec{Name: name, Image: "img", Labels: labels})
		if err != nil {
			t.Fatal(err)
		}
		_ = c
	}
	dk.AddImage("img")
	mk("rig-acme-x1-coder", map[string]string{"rig.home": "/elsewhere", "rig.vessel": "acme", "rig.ticket": "x1", "rig.role": "coder", "rig.service": "api", "rig.title": "Elsewhere", "rig.phase": "implement"})
	mk("rig-x1-api-agent", map[string]string{"rig.home": "/elsewhere", "rig.ticket": "x0", "rig.role": "agent", "rig.service": "api"})
	mk("rig-x0-proxy", map[string]string{"rig.home": "/elsewhere", "rig.ticket": "x0", "rig.role": "proxy"})

	stdout, _, _ := rig(t, d, "ps")
	if strings.Contains(stdout, "acme") || strings.Contains(stdout, "x1") {
		t.Errorf("ps without --all shows another vessel's containers:\n%s", stdout)
	}
	stdout, _, code := rig(t, d, "ps", "--all", "--json")
	var rows []psRow
	if err := json.Unmarshal([]byte(stdout), &rows); err != nil || code != 0 || len(rows) != 4 {
		t.Fatalf("ps --all: %v %d\n%s", err, code, stdout)
	}
	byName := map[string]psRow{}
	for _, r := range rows {
		byName[r.Container] = r
	}
	if r := byName["rig-acme-x1-coder"]; r.Vessel != "acme" || r.Title != "Elsewhere" || r.Phase != "implement" || r.Agent != "exited" || r.State != "created" || r.Pids != nil {
		t.Errorf("other vessel's container = %+v", r)
	}
	if r := byName["rig-x1-api-agent"]; r.Role != "coder" || r.Vessel != "" {
		t.Errorf("legacy agent = %+v", r)
	}
	if r := byName["rig-x0-proxy"]; r.Role != "egress" {
		t.Errorf("legacy proxy = %+v", r)
	}
}

func TestPsWithNoContainers(t *testing.T) {
	_, d, _, _, _ := newEnvFull(t)
	if stdout, _, code := rig(t, d, "ps"); code != 0 || !strings.Contains(stdout, "no rig containers") {
		t.Errorf("ps: %d %q", code, stdout)
	}
	if stdout, _, code := rig(t, d, "ps", "--json"); code != 0 || strings.TrimSpace(stdout) != "[]" {
		t.Errorf("ps --json: %d %q", code, stdout)
	}
}
