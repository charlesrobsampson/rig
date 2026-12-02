package config_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charlesrobsampson/rig/internal/config"
)

// loadMachine writes doc as the default (machine) config and loads it.
func loadMachine(t *testing.T, doc string) (config.Global, error) {
	t.Helper()
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "rig")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(doc), 0o600); err != nil {
		t.Fatal(err)
	}
	return config.LoadGlobal(config.GlobalOptions{Env: env{}.get, UserHome: func() (string, error) { return home, nil }})
}

func TestMachineSettingsAndSeaLoad(t *testing.T) {
	g, err := loadMachine(t, `{"machine":{"max_agents":4,"max_month_usd":50.5},"sea":"blue-1"}`)
	if err != nil {
		t.Fatal(err)
	}
	if g.Machine.MaxAgents != 4 || g.Machine.MaxMonthUSD != 50.5 || g.Sea != "blue-1" {
		t.Fatalf("got %+v sea %q", g.Machine, g.Sea)
	}
	if !strings.HasSuffix(g.Machine.Record, filepath.Join(".config", "rig", "machine-slots.json")) {
		t.Fatalf("record %q", g.Machine.Record)
	}
}

func TestNoMachineSettingMeansNoCap(t *testing.T) {
	g, err := load(t, "", env{})
	if err != nil {
		t.Fatal(err)
	}
	if g.Machine.MaxAgents != 0 || g.Machine.MaxMonthUSD != 0 || g.Sea != "" {
		t.Fatalf("got %+v", g)
	}
}

func TestMachineAndSeaAreValidated(t *testing.T) {
	for doc, want := range map[string]string{
		`{"machine":{"max_agents":-1}}`:      "machine.max_agents",
		`{"machine":{"max_month_usd":-2}}`:   "machine.max_month_usd",
		`{"sea":"a b"}`:                      "sea:",
		`{"machine":{"max_agents":2,"x":1}}`: "unknown",
	} {
		if _, err := loadMachine(t, doc); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %v, want %q", doc, err, want)
		}
	}
}

func TestAVesselCannotSetTheMachineCap(t *testing.T) {
	home := t.TempDir()
	vessel := filepath.Join(t.TempDir(), "osmo.json")
	if err := os.WriteFile(vessel, []byte(`{"machine":{"max_agents":99}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	_, err := config.LoadGlobal(config.GlobalOptions{Path: vessel, Env: env{}.get, UserHome: func() (string, error) { return home, nil }})
	if err == nil || !strings.Contains(err.Error(), "machine:") {
		t.Fatalf("got %v", err)
	}
}

func TestTheMachineLayerSetsTheCapForEveryVessel(t *testing.T) {
	home := t.TempDir()
	dir := filepath.Join(home, ".config", "rig")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "config.json"), []byte(`{"machine":{"max_agents":3}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	vessel := filepath.Join(t.TempDir(), "osmo.json")
	if err := os.WriteFile(vessel, []byte(`{"sea":"north"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	g, err := config.LoadGlobal(config.GlobalOptions{Path: vessel, Env: env{}.get, UserHome: func() (string, error) { return home, nil }})
	if err != nil {
		t.Fatal(err)
	}
	if g.Machine.MaxAgents != 3 || g.Sea != "north" {
		t.Fatalf("got %+v %q", g.Machine, g.Sea)
	}
}
