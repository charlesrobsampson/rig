package dockercli

import "testing"

func TestParseStatsReadsPidsAndMemoryInDockersUnits(t *testing.T) {
	st, err := parseStats("12|150.5MiB / 7.667GiB\n")
	if err != nil || st.Pids != 12 || st.MemBytes != 157810688 || st.MemLimit != 8232378564 {
		t.Errorf("stats = %+v, %v", st, err)
	}
	if st, err := parseStats("3|900kB / 1GB"); err != nil || st.MemBytes != 900_000 || st.MemLimit != 1_000_000_000 {
		t.Errorf("stats = %+v, %v", st, err)
	}
	for _, bad := range []string{"", "x|1MiB / 2MiB", "5"} {
		if _, err := parseStats(bad); err == nil {
			t.Errorf("parseStats(%q) succeeded", bad)
		}
	}
}
