package lifecycle_test

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/config"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/lifecycle"
	"github.com/charlesrobsampson/rig/internal/state"
	"github.com/charlesrobsampson/rig/internal/testkit"
)

// vesselOptions are the options of a lifecycle for one vessel (its own home, directory
// and state) on a Docker that other vessels share.
func vesselOptions(f *fixture, raw *testkit.FakeDocker, vessel string) lifecycle.Options {
	return lifecycle.Options{
		Dir: f.dir, States: f.states, Bus: f.bus, Vessel: vessel, Docker: docker.Scoped(raw, "/homes/"+vessel),
		HealthProbe: (&probeFn{healthy: true}).probe, EgressBinary: fakeProxyBinary,
		Global:              config.Global{Defaults: config.Defaults{Sandbox: domain.SandboxContainer, NetworkMode: domain.NetworkInternal, BranchPrefix: "rig/"}},
		ServiceStartTimeout: 60 * time.Second, HealthPoll: time.Millisecond, Settle: 20 * time.Millisecond, StopGrace: time.Second,
	}
}

func vesselOnDocker(t *testing.T, raw *testkit.FakeDocker, vessel string) *fixture {
	t.Helper()
	f := newFixture(t, domain.SandboxContainer)
	f.lc = lifecycle.New(vesselOptions(f, raw, vessel))
	return f
}

func (f *fixture) createWithImage(id string) {
	f.t.Helper()
	repo := testkit.NewRepo(f.t)
	// No port: two homes on one machine would each pick the same first host port.
	withService(f.t, f.create(id, repo), repo, true, "build: {dockerfile: Dockerfile}\n      start: \"node server.js\"")
}

func hasNetwork(t *testing.T, d docker.Docker, name string) bool {
	t.Helper()
	_, err := d.InspectNetwork(ctx, name)
	return err == nil
}

// Two vessels on one Docker run a ticket of the same id side by side: each has its own
// network, egress network and image, and stopping one leaves the other's alone.
func TestTwoVesselsRunTheSameTicketIDSideBySide(t *testing.T) {
	t.Parallel()
	raw := testkit.NewFakeDocker()
	osmo, jybe := vesselOnDocker(t, raw, "osmo"), vesselOnDocker(t, raw, "jybe")
	osmo.createWithImage("ask-1")
	jybe.createWithImage("ask-1")
	a := osmo.mustStart("ask-1", domain.SandboxContainer)
	b := jybe.mustStart("ask-1", domain.SandboxContainer)

	if a.Network.Name != "rig-osmo-ask-1" || a.Network.Egress != "rig-osmo-ask-1-egress" ||
		b.Network.Name != "rig-jybe-ask-1" || b.Network.Egress != "rig-jybe-ask-1-egress" {
		t.Fatalf("networks = %+v and %+v", a.Network, b.Network)
	}
	for _, ref := range []string{"rig-osmo-ask-1-svc1:latest", "rig-jybe-ask-1-svc1:latest"} {
		if ok, _ := raw.ImageExists(ctx, ref); !ok {
			t.Errorf("image %s was not built", ref)
		}
	}
	if c := containerByService(a)["svc1"]; !c.Running {
		t.Errorf("osmo's service = %+v", c)
	}
	if c := containerByService(b)["svc1"]; !c.Running {
		t.Errorf("jybe's service = %+v", c)
	}

	osmo.mustStop("ask-1", true, false)
	if hasNetwork(t, raw, "rig-osmo-ask-1") || hasNetwork(t, raw, "rig-osmo-ask-1-egress") {
		t.Error("osmo's networks are still there after its stop")
	}
	for _, n := range []string{"rig-jybe-ask-1", "rig-jybe-ask-1-egress"} {
		if !hasNetwork(t, raw, n) {
			t.Errorf("stopping osmo's ticket removed %s", n)
		}
	}
	if ok, _ := raw.ImageExists(ctx, "rig-jybe-ask-1-svc1:latest"); !ok {
		t.Error("stopping osmo's ticket removed jybe's image")
	}
	jybe.mustStop("ask-1", true, false)
	if got := networkNames(t, raw); len(got) != 0 {
		t.Errorf("networks left: %v", got)
	}
}

// A network of the same name that another home made no longer fails a start: the new
// name carries the vessel.
func TestAStartNoLongerCollidesWithAnotherHomesNetworkOfTheOldName(t *testing.T) {
	t.Parallel()
	raw := testkit.NewFakeDocker()
	other := docker.Labels("ask-1", "", docker.RoleNetwork)
	other[docker.LabelHome] = "/homes/osmo"
	if _, err := raw.CreateNetwork(ctx, docker.NetworkSpec{Name: "rig-ask-1", Labels: other}); err != nil {
		t.Fatal(err)
	}
	f := vesselOnDocker(t, raw, "jybe")
	f.createWithImage("ask-1")
	res := f.mustStart("ask-1", domain.SandboxContainer)
	if res.Network.Name != "rig-jybe-ask-1" {
		t.Errorf("network = %+v", res.Network)
	}
	f.mustStop("ask-1", true, false)
	if !hasNetwork(t, raw, "rig-ask-1") {
		t.Error("the other home's network was removed")
	}
}

// oldNamed makes the networks a ticket started before the vessel was in the names
// would have, and records them in its state.
func oldNamed(t *testing.T, f *fixture, raw *testkit.FakeDocker, home, id string) (main, egress docker.NetworkInfo) {
	t.Helper()
	labels := func() map[string]string {
		l := docker.Labels(id, "", docker.RoleNetwork)
		l[docker.LabelHome] = home
		return l
	}
	var err error
	if main, err = raw.CreateNetwork(ctx, docker.NetworkSpec{Name: "rig-" + id, Internal: true, Labels: labels()}); err != nil {
		t.Fatal(err)
	}
	if egress, err = raw.CreateNetwork(ctx, docker.NetworkSpec{Name: "rig-" + id + "-egress", Labels: labels()}); err != nil {
		t.Fatal(err)
	}
	img := docker.Labels(id, "svc1", docker.RoleService)
	img[docker.LabelHome] = home
	raw.AddImageInfo(docker.ImageInfo{Ref: "rig-" + id + "-svc1:latest", Size: 10, Labels: img})
	err = f.states.Update(filepath.Join(f.dir, id, "state.json"), func(s *state.State) error {
		s.Network = state.Network{Name: main.Name, ID: main.ID}
		s.EgressNetwork = &state.Network{Name: egress.Name, ID: egress.ID}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	return main, egress
}

// A ticket made under the old names stops and is discarded: its old-named networks are
// found by what its state recorded and removed, and the vessel's other ticket is not
// touched.
func TestAnOldNamedTicketStopsAndIsDiscarded(t *testing.T) {
	t.Parallel()
	raw := testkit.NewFakeDocker()
	f := vesselOnDocker(t, raw, "osmo")
	f.createWithImage("old1")
	f.createWithImage("new1")
	oldNamed(t, f, raw, "/homes/osmo", "old1")
	f.mustStart("new1", domain.SandboxContainer)

	res, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "old1", Force: true, Discard: true})
	if err != nil {
		t.Fatal(err)
	}
	if hasNetwork(t, raw, "rig-old1") || hasNetwork(t, raw, "rig-old1-egress") {
		t.Errorf("the old-named networks are still there; removed = %v", res.Resources)
	}
	if !hasNetwork(t, raw, "rig-osmo-new1") {
		t.Error("the new-named ticket's network was removed")
	}
}

// Starting a ticket that still has its old networks keeps them; a ticket stopped and
// started again gets the new names.
func TestStartKeepsOldNetworksInUseAndAFreshStartRenames(t *testing.T) {
	t.Parallel()
	raw := testkit.NewFakeDocker()
	f := vesselOnDocker(t, raw, "osmo")
	f.createWithImage("old1")
	main, egress := oldNamed(t, f, raw, "/homes/osmo", "old1")

	res := f.mustStart("old1", domain.SandboxContainer)
	if res.Network.Name != "rig-old1" || res.Network.ID != main.ID || res.Network.Egress != egress.Name {
		t.Fatalf("network = %+v, want the old ones kept", res.Network)
	}
	if got := networkNames(t, raw); len(got) != 2 {
		t.Errorf("networks = %v", got)
	}

	f.mustStop("old1", true, true)
	if got := networkNames(t, raw); len(got) != 0 {
		t.Fatalf("networks after stop = %v", got)
	}
	res = f.mustStart("old1", domain.SandboxContainer)
	if res.Network.Name != "rig-osmo-old1" || res.Network.Egress != "rig-osmo-old1-egress" {
		t.Errorf("network after a stop and a start = %+v, want the new names", res.Network)
	}
}

// A service image built under the old tag is still the agent's base: it is found by its
// labels, not by the rebuilt name.
func TestAServiceImageOfTheOldNameIsFoundByItsLabels(t *testing.T) {
	t.Parallel()
	raw := testkit.NewFakeDocker()
	f := vesselOnDocker(t, raw, "osmo")
	f.createWithImage("old1")
	oldNamed(t, f, raw, "/homes/osmo", "old1")
	if got, err := lifecycle.ServiceImageForTest(f.lc, "old1", "svc1"); err != nil || got != "rig-old1-svc1:latest" {
		t.Errorf("image = %q, %v; want the old-tagged one", got, err)
	}
	if got, err := lifecycle.ServiceImageForTest(f.lc, "none", "svc1"); err != nil || got != "rig-osmo-none-svc1:latest" {
		t.Errorf("image of an unbuilt service = %q, %v; want the new name", got, err)
	}
}

// The state forgets each recorded network by its own name: a stop that removed the main
// network but could not remove the old-named egress one (a foreign container is still
// on it) keeps the egress record, and a later stop that removes it clears it.
func TestStateForgetsAnOldNamedEgressNetworkOnlyWhenItIsGone(t *testing.T) {
	t.Parallel()
	raw := testkit.NewFakeDocker()
	raw.AddImage("img")
	clock := testkit.NewFakeClock(epoch)
	f := vesselOnDocker(t, raw, "osmo")
	f.createWithImage("old1")
	_, egress := oldNamed(t, f, raw, "/homes/osmo", "old1")
	f.mustStart("old1", domain.SandboxContainer) // keeps the old networks
	// A start needs the real clock to see its proxy come up; the stops wait for containers
	// to detach on the fake one.
	opts := vesselOptions(f, raw, "osmo")
	opts.Clock = clock
	f.lc = lifecycle.New(opts)
	c, err := raw.CreateContainer(ctx, docker.ContainerSpec{Name: "foreign", Image: "img", Network: egress.Name}) // no labels: not rig's
	if err != nil {
		t.Fatal(err)
	}
	raw.StartContainer(ctx, c.ID)

	done := make(chan error, 1)
	go func() { _, err := f.stop("old1", true, true); done <- err }()
	deadline := time.After(testkit.WaitLimit)
wait:
	for {
		clock.Advance(time.Second) // the wait for the container to detach runs on the fake clock
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("the stop succeeded with a container still on the egress network")
			}
			break wait
		case <-deadline:
			t.Fatal("stop never gave up")
		case <-time.After(time.Millisecond):
		}
	}
	st := f.state("old1")
	if st.Network.Name != "" {
		t.Errorf("the main network is gone but state records %+v", st.Network)
	}
	if st.EgressNetwork == nil || st.EgressNetwork.Name != egress.Name {
		t.Fatalf("the egress network is still there but state records %+v", st.EgressNetwork)
	}

	if err := raw.RemoveContainer(ctx, c.ID, true); err != nil {
		t.Fatal(err)
	}
	f.mustStop("old1", true, true)
	if st := f.state("old1"); st.EgressNetwork != nil {
		t.Errorf("the egress network is gone but state records %+v", st.EgressNetwork)
	}
}

// The other way round: the old-named egress network is already gone and the main one
// cannot be removed (a foreign container is on it). The failed stop keeps the main
// record and forgets the egress one.
func TestAFailedStopForgetsAnOldNamedEgressNetworkThatIsGone(t *testing.T) {
	t.Parallel()
	raw := testkit.NewFakeDocker()
	raw.AddImage("img")
	clock := testkit.NewFakeClock(epoch)
	f := vesselOnDocker(t, raw, "osmo")
	f.createWithImage("old1")
	main, egress := oldNamed(t, f, raw, "/homes/osmo", "old1")
	f.mustStart("old1", domain.SandboxContainer)
	opts := vesselOptions(f, raw, "osmo")
	opts.Clock = clock
	f.lc = lifecycle.New(opts)

	c, err := raw.CreateContainer(ctx, docker.ContainerSpec{Name: "foreign", Image: "img", Network: main.Name})
	if err != nil {
		t.Fatal(err)
	}
	raw.StartContainer(ctx, c.ID)
	// The proxy is on the egress network; take it off by removing it with the network.
	raw.RemoveContainer(ctx, "rig-osmo-old1-egress", true)
	if err := raw.RemoveNetwork(ctx, egress.ID); err != nil {
		t.Fatal(err)
	}

	done := make(chan error, 1)
	go func() { _, err := f.stop("old1", true, true); done <- err }()
	deadline := time.After(testkit.WaitLimit)
	for {
		clock.Advance(time.Second)
		select {
		case err := <-done:
			if err == nil {
				t.Fatal("the stop succeeded with a container still on the main network")
			}
			st := f.state("old1")
			if st.Network.Name != main.Name {
				t.Errorf("the main network is still there but state records %+v", st.Network)
			}
			if st.EgressNetwork != nil {
				t.Errorf("the egress network is gone but state records %+v", st.EgressNetwork)
			}
			return
		case <-deadline:
			t.Fatal("stop never gave up")
		case <-time.After(time.Millisecond):
		}
	}
}
