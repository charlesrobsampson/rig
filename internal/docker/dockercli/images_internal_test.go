package dockercli

import "testing"

func TestParseSize(t *testing.T) {
	for in, want := range map[string]int64{"0B": 0, "1.5kB": 1500, "512MB": 512e6, "34.2GB": 34200000000} {
		if got, err := parseSize(in); err != nil || got != want {
			t.Errorf("parseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	if _, err := parseSize("lots"); err == nil {
		t.Error("parseSize(lots) succeeded")
	}
}

func TestParseDiskUsageAndImages(t *testing.T) {
	u, err := parseDiskUsage("Images\t34.2GB\nContainers\t1MB\nBuild Cache\t10GB\n")
	if err != nil || u.ImageBytes != 34200000000 || u.BuildCacheBytes != 10e9 {
		t.Errorf("usage = %+v, %v", u, err)
	}
	imgs, err := parseImages(`[{"Id":"sha256:a","RepoTags":["rig-agent:1","rig-agent:2","<none>:<none>"],"Size":5,"Created":"2026-11-01T10:00:00Z","Config":{"Labels":{"rig.role":"agent"}}}]`)
	if err != nil || len(imgs) != 2 || imgs[0].Ref != "rig-agent:1" || imgs[0].Labels["rig.role"] != "agent" || imgs[0].Created.IsZero() {
		t.Errorf("images = %+v, %v", imgs, err)
	}
}
