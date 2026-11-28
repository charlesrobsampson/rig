package main

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/docker"
)

func psEnv(t *testing.T) deps {
	t.Helper()
	_, d, repo, _, dk := newEnvFull(t)
	newTicket(t, d, "demo", repo)
	if _, stderr, code := rig(t, d, "start", "demo"); code != 0 {
		t.Fatalf("start: %q", stderr)
	}
	dk.SetStats("rig-default-demo-coder", docker.ContainerStats{MemBytes: 150 << 20})
	dk.SetPids("rig-default-demo-coder", 12)
	return d
}

func TestPsAsksTheDaemonForThisVesselsContainers(t *testing.T) {
	d := psEnv(t)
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
	if row[0] != "default" || row[1] != "demo" || row[2] != "coder" || !strings.Contains(lines[1], "plan") || !strings.Contains(lines[1], "12") || !strings.Contains(lines[1], "150MiB") {
		t.Errorf("row = %q", lines[1])
	}
}

func TestPsJSONIsTheDaemonsResult(t *testing.T) {
	d := psEnv(t)
	stdout, _, code := rig(t, d, "ps", "--json")
	var res api.PsResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil || code != 0 || len(res.Containers) != 1 {
		t.Fatalf("ps --json: %v %d\n%s", err, code, stdout)
	}
	r := res.Containers[0]
	if res.Vessel != "default" || r.Vessel != "default" || r.Ticket != "demo" || r.Role != "coder" || r.Service != "svc1" || r.Title != "Ticket demo" || r.Phase != "plan" ||
		r.Container != "rig-default-demo-coder" || r.State != "running" || r.Pids == nil || *r.Pids != 12 || r.MemBytes == nil || *r.MemBytes != 150<<20 {
		t.Errorf("result = %+v", res)
	}
	if r.Agent == "" || r.Agent == "exited" {
		t.Errorf("agent = %q, want the agent's state", r.Agent)
	}
}

func TestPsWithNoContainers(t *testing.T) {
	_, d, _, _, _ := newEnvFull(t)
	if stdout, _, code := rig(t, d, "ps"); code != 0 || !strings.Contains(stdout, "no rig containers") {
		t.Errorf("ps: %d %q", code, stdout)
	}
	var res api.PsResult
	if stdout, _, code := rig(t, d, "ps", "--json"); code != 0 || json.Unmarshal([]byte(stdout), &res) != nil || res.Containers == nil || len(res.Containers) != 0 {
		t.Errorf("ps --json: %d %q", code, stdout)
	}
}

func TestPsAllAsksEveryRunningVesselAndNamesTheOthers(t *testing.T) {
	work, _ := twoVessels(t)
	startDaemon(t, work)
	stdout, stderr, code := rig(t, noSpawn(t), "ps", "--all")
	if code != 0 || !strings.Contains(stdout, "no rig containers") || !strings.Contains(stderr, "home:") {
		t.Errorf("ps --all: %d\n%s\n%s", code, stdout, stderr)
	}
	stdout, _, code = rig(t, noSpawn(t), "ps", "--all", "--json")
	var res api.PsResult
	if code != 0 || json.Unmarshal([]byte(stdout), &res) != nil || res.Containers == nil {
		t.Errorf("ps --all --json: %d %q", code, stdout)
	}
}
