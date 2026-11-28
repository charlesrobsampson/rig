package dockercli

import (
	"testing"
	"time"
)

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

func TestParseContainersReadsWhenARunningContainerStarted(t *testing.T) {
	const doc = `[{"Id":"a","Name":"/x","State":{"Status":"running","StartedAt":"2026-11-28T10:03:04.123456789Z"},"Config":{}},
	{"Id":"b","Name":"/y","State":{"Status":"created","StartedAt":"0001-01-01T00:00:00Z"},"Config":{}}]`
	infos, err := parseContainers(doc)
	if err != nil || len(infos) != 2 {
		t.Fatal(err, infos)
	}
	if want := time.Date(2026, 11, 28, 10, 3, 4, 123456789, time.UTC); !infos[0].Started.Equal(want) {
		t.Errorf("Started = %v, want %v", infos[0].Started, want)
	}
	if !infos[1].Started.IsZero() {
		t.Errorf("a container that never started has Started = %v", infos[1].Started)
	}
}
