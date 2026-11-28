package tui

import (
	"strings"
	"testing"

	"github.com/charlesrobsampson/rig/internal/api"
)

func TestADashboardRowShowsARejectedRecord(t *testing.T) {
	ts := api.TicketSummary{ID: "x", Phase: "implement", Rejected: &api.RejectedSummary{Service: "api"}}
	if got := phaseCell(ts); !strings.Contains(got, "rejected record") {
		t.Errorf("phase cell = %q", got)
	}
}
