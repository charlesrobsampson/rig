package main

import (
	"strings"
	"testing"

	"github.com/charlesrobsampson/rig/internal/api"
)

func TestARejectedRecordShowsInThePhaseCell(t *testing.T) {
	ts := api.TicketSummary{ID: "x", Phase: "implement", Rejected: &api.RejectedSummary{Service: "api", Why: "cut off"}}
	if got := phaseCell(ts, nil); !strings.Contains(got, "rejected record") {
		t.Errorf("phase cell = %q", got)
	}
	ts.Rejected = nil
	if got := phaseCell(ts, nil); strings.Contains(got, "rejected") {
		t.Errorf("phase cell = %q", got)
	}
}
