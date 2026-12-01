package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charlesrobsampson/rig/internal/api"
)

func TestStopAbandonClosesTheTicketOutAndKeepsItsRecord(t *testing.T) {
	home, d, _, checkout := startedTicket(t)
	plugins := filepath.Join(home, "tickets", "demo", ".rig-claude", "svc1", "plugins", "p.bin")
	os.MkdirAll(filepath.Dir(plugins), 0o700)
	os.WriteFile(plugins, []byte("big"), 0o600)

	stdout, stderr, code := rig(t, d, "stop", "demo", "--abandon")
	if code != 0 || !strings.Contains(stdout, "closed out: closed") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	for _, gone := range []string{checkout, plugins} {
		if _, err := os.Stat(gone); !os.IsNotExist(err) {
			t.Errorf("%s remains", gone)
		}
	}
	for _, kept := range []string{"plan.md", "closeout.json", "state.json"} {
		if _, err := os.Stat(filepath.Join(home, "tickets", "demo", kept)); err != nil {
			t.Errorf("%s: %v", kept, err)
		}
	}
	if _, stderr, code := rig(t, d, "stop", "demo", "--abandon", "--discard", "--yes"); code != 2 {
		t.Errorf("abandon with discard: code %d, stderr %q; want a usage error", code, stderr)
	}
}

func TestCloseoutRefusesAnOpenTicketAndDryRunChangesNothing(t *testing.T) {
	home, d, _, checkout := startedTicket(t)
	if _, stderr, code := rig(t, d, "closeout", "demo"); code == 0 || !strings.Contains(stderr, "not finished") {
		t.Errorf("closeout of an open ticket: code %d, stderr %q", code, stderr)
	}
	if _, stderr, code := rig(t, d, "closeout"); code != 2 {
		t.Errorf("closeout with no target: code %d, stderr %q; want a usage error", code, stderr)
	}
	stdout, stderr, code := rig(t, d, "closeout", "--all-done", "--dry-run", "--json")
	if code != 0 {
		t.Fatalf("code %d, stderr %q", code, stderr)
	}
	var res api.CloseoutResult
	if err := json.Unmarshal([]byte(stdout), &res); err != nil || !res.DryRun || len(res.Tickets) != 0 {
		t.Errorf("result = %+v, %v", res, err)
	}
	if _, err := os.Stat(checkout); err != nil {
		t.Error("the open ticket's checkout was touched")
	}
	_ = home
}

func TestGCReportsDiskUseAsJSONAndAsATable(t *testing.T) {
	_, d, _, _ := startedTicket(t)
	stdout, stderr, code := rig(t, d, "gc", "--json")
	var res []api.GCResult
	if code != 0 || json.Unmarshal([]byte(stdout), &res) != nil || len(res) != 1 || res[0].Tickets.Open != 1 || res[0].Tickets.OpenBytes <= 0 {
		t.Fatalf("code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if stdout, _, code := rig(t, d, "gc"); code != 0 || !strings.Contains(stdout, "OPEN TICKETS") {
		t.Errorf("table: code %d\n%s", code, stdout)
	}
}

func TestStopDiscardWorksOnATicketWhoseYAMLIsInvalid(t *testing.T) {
	home, d, _, _ := startedTicket(t)
	yaml := filepath.Join(home, "tickets", "demo", "ticket.yaml")
	data, err := os.ReadFile(yaml)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(yaml, append(data, "review: {}\nservices_typo: 1\n"...), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := rig(t, d, "stop", "demo"); code == 0 || !strings.Contains(stderr, "ticket.yaml") {
		t.Errorf("plain stop: code %d, stderr %q; want the validation error", code, stderr)
	}
	stdout, stderr, code := rig(t, d, "stop", "demo", "--discard", "--yes")
	if code != 0 || !strings.Contains(stdout, "ignored these problems in ticket.yaml") || !strings.Contains(stdout, "services_typo") || !strings.Contains(stdout, "archived as:") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
	if _, err := os.Stat(filepath.Join(home, "tickets", "demo")); !os.IsNotExist(err) {
		t.Error("the ticket directory is still there")
	}
}

func TestStopDiscardSaysWhenTheServicesCouldNotBeRead(t *testing.T) {
	home, d, _, _ := startedTicket(t)
	if err := os.WriteFile(filepath.Join(home, "tickets", "demo", "ticket.yaml"), []byte("id: [unclosed\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := rig(t, d, "stop", "demo", "--discard", "--yes")
	if code != 0 || !strings.Contains(stdout, "could not read the services of demo") || !strings.Contains(stdout, "archived as:") {
		t.Fatalf("code %d, stdout %q, stderr %q", code, stdout, stderr)
	}
}
