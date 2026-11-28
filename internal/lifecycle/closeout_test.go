package lifecycle_test

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/config"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/lifecycle"
	"github.com/charlesrobsampson/rig/internal/pricing"
	"github.com/charlesrobsampson/rig/internal/state"
	"github.com/charlesrobsampson/rig/internal/testkit"
	"github.com/charlesrobsampson/rig/internal/usage"
)

type closeFixture struct {
	*fixture
	clock  *testkit.FakeClock
	docker *testkit.FakeDocker
}

func newCloseFixture(t *testing.T) *closeFixture {
	t.Helper()
	f := newFixture(t, domain.SandboxContainer)
	c := &closeFixture{fixture: f, clock: testkit.NewFakeClock(epoch), docker: testkit.NewFakeDocker()}
	f.lc = lifecycle.New(lifecycle.Options{Dir: f.dir, States: f.states, Bus: f.bus, Clock: c.clock, Docker: c.docker, Global: config.Global{
		Defaults: config.Defaults{Sandbox: domain.SandboxContainer, BranchPrefix: "rig/"},
		Closeout: config.Closeout{TranscriptsRawDays: 30, TranscriptsKeepDays: 365, BuildCacheKeepGB: 10},
	}})
	return c
}

const transcript = `{"type":"user","timestamp":"2026-11-09T12:10:00Z"}
{"type":"assistant","timestamp":"2026-11-09T12:20:00Z","requestId":"r1","message":{"id":"m1","model":"claude-sonnet-5-5","usage":{"input_tokens":10,"cache_creation_input_tokens":100,"cache_read_input_tokens":1000,"output_tokens":50}}}
`

// recordFiles are what a closeout must keep, with the content they had.
var recordFiles = map[string]string{
	"plan.md": "# plan\n", "tasks.md": "- [x] done\n", "pr.md": "the description\n", "journal.jsonl": "{\"kind\":\"note\"}\n",
	"timeline.jsonl": "{\"seq\":1}\n", "messages.jsonl": "{\"text\":\"hi\"}\n", "review/round-1.md": "findings\n", "tester/result.md": "passed\n",
}

// finish starts a ticket, leaves its work committed and its junk in place, and moves it to done.
func (c *closeFixture) finish(id string, repo *testkit.Repo) (path string, checkout string) {
	c.t.Helper()
	path = c.create(id, repo)
	started := c.mustStart(id, "")
	checkout = started.Checkouts[0].Path
	commitAt(c.t, checkout, "work.txt", "work\n")
	for name, content := range recordFiles {
		write(c.t, filepath.Join(path, name), content)
	}
	for _, junk := range []string{"plugins/p/big.bin", "cache/c.bin", "backups/b.json"} {
		write(c.t, filepath.Join(path, ".rig-claude", "svc1", junk), strings.Repeat("x", 4096))
	}
	write(c.t, filepath.Join(path, ".rig-claude", "svc1", "settings.json"), "{}\n")
	write(c.t, filepath.Join(path, ".rig-claude", "svc1", "projects", "-work", "s.jsonl"), transcript)
	c.markDone(id)
	return path, checkout
}

func (c *closeFixture) markDone(id string) {
	c.t.Helper()
	err := c.states.Update(filepath.Join(c.dir, id, "state.json"), func(s *state.State) error {
		s.Phase = domain.PhaseDone
		s.Transitions = append(s.Transitions, state.Transition{From: domain.PhasePush, To: domain.PhaseDone, By: "human", At: c.clock.Now()})
		ss := s.Services["svc1"]
		ss.Agent.Cost = &state.Cost{USD: 0.5}
		s.Services["svc1"] = ss
		return nil
	})
	if err != nil {
		c.t.Fatal(err)
	}
}

func write(t *testing.T, path, content string) {
	t.Helper()
	os.MkdirAll(filepath.Dir(path), 0o700)
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func (c *closeFixture) closeout(id string) (api.CloseoutResult, error) {
	return c.lc.Closeout(ctx, api.CloseoutParams{ID: id})
}

func (c *closeFixture) mustCloseout(id string) api.CloseoutTicket {
	c.t.Helper()
	res, err := c.closeout(id)
	if err != nil || len(res.Tickets) != 1 {
		c.t.Fatalf("closeout %s = %+v, %v", id, res, err)
	}
	return res.Tickets[0]
}

func listing(t *testing.T, dir string) string {
	t.Helper()
	var out []string
	filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err == nil {
			info, _ := d.Info()
			out = append(out, p+" "+info.ModTime().String()+" "+string(rune(info.Size())))
		}
		return nil
	})
	return strings.Join(out, "\n")
}

func TestCloseoutKeepsTheRecordAndRemovesTheRest(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	repo := testkit.NewRepo(t)
	path, checkout := c.finish("demo", repo)
	sha := testkit.RunGit(t, checkout, "rev-parse", "HEAD")

	ct := c.mustCloseout("demo")
	if ct.Status != "closed" || ct.BytesAfter >= ct.BytesBefore {
		t.Errorf("result = %+v", ct)
	}
	if exists(checkout) {
		t.Error("the checkout is still there")
	}
	if tip := branchTip(repo, "rig/demo/svc1"); tip != sha {
		t.Errorf("the work is not on the branch in the main repository: %q, want %q", tip, sha)
	}
	for _, gone := range []string{"plugins", "cache", "backups"} {
		if exists(filepath.Join(path, ".rig-claude", "svc1", gone)) {
			t.Errorf(".rig-claude/svc1/%s is still there", gone)
		}
	}
	for name, content := range recordFiles {
		if got, err := os.ReadFile(filepath.Join(path, name)); err != nil || (string(got) != content && !(name == "timeline.jsonl" && strings.HasPrefix(string(got), content))) { // stopping appends to the timeline
			t.Errorf("%s = %q, %v; want it kept as it was", name, got, err)
		}
	}
	for _, kept := range []string{"state.json", "ticket.yaml", ".rig-claude/svc1/settings.json", ".rig-claude/svc1/projects/-work/s.jsonl"} {
		if !exists(filepath.Join(path, kept)) {
			t.Errorf("%s was removed", kept)
		}
	}
	rec := c.readCloseout(path)
	if rec.BytesBefore != ct.BytesBefore || rec.BytesAfter != ct.BytesAfter || !rec.ClosedAt.Equal(epoch) || rec.Transcripts != "raw" {
		t.Errorf("closeout.json = %+v", rec)
	}
}

func TestCloseoutRefusesATicketThatIsNotFinished(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	path := c.create("demo", testkit.NewRepo(t))
	started := c.mustStart("demo", "")
	_, err := c.closeout("demo")
	var apiErr *api.Error
	if !errors.As(err, &apiErr) || apiErr.Code != api.CodeConflict {
		t.Fatalf("closeout of an open ticket = %v, want a conflict", err)
	}
	if !exists(started.Checkouts[0].Path) || exists(filepath.Join(path, "closeout.json")) {
		t.Error("a refused closeout changed the ticket")
	}
	if _, err := c.lc.Closeout(ctx, api.CloseoutParams{}); err == nil {
		t.Error("closeout with no target was accepted")
	}
}

func TestACloseoutDryRunChangesNothingAndSaysWhatWouldGo(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	path, checkout := c.finish("demo", testkit.NewRepo(t))
	c.docker.AddImageInfo(docker.ImageInfo{Ref: "rig-agent:old", Size: 7, Labels: map[string]string{docker.LabelRole: docker.RoleAgent}})
	c.docker.AddImageInfo(docker.ImageInfo{Ref: "rig-agent:new", Size: 7, Labels: map[string]string{docker.LabelRole: docker.RoleAgent}})
	c.docker.SetBuildCache(50 << 30)
	before, images := listing(t, path), c.images()

	res, err := c.lc.Closeout(ctx, api.CloseoutParams{ID: "demo", DryRun: true})
	if err != nil {
		t.Fatal(err)
	}
	if after := listing(t, path); after != before || !exists(checkout) {
		t.Error("a dry run changed the ticket")
	}
	if got := c.images(); got != images {
		t.Errorf("a dry run removed images: %s, was %s", got, images)
	}
	if c.docker.PrunedTo() != -1 {
		t.Error("a dry run pruned the build cache")
	}
	ct := res.Tickets[0]
	if !res.DryRun || ct.BytesAfter >= ct.BytesBefore || len(ct.Removed) == 0 {
		t.Errorf("ticket = %+v", ct)
	}
	if len(res.Images) != 1 || res.Images[0].Ref != "rig-agent:old" || res.BuildCache == nil || res.BuildCache.After != 10<<30 || res.BytesFreed <= 7 {
		t.Errorf("images %+v, cache %+v, freed %d", res.Images, res.BuildCache, res.BytesFreed)
	}
}

func (c *closeFixture) images() string {
	list, _ := c.docker.ListImages(ctx, nil)
	var refs []string
	for _, i := range list {
		refs = append(refs, i.Ref)
	}
	return strings.Join(refs, ",")
}

func (c *closeFixture) readCloseout(path string) (rec struct {
	ClosedAt    time.Time `json:"closed_at"`
	BytesBefore int64     `json:"bytes_before"`
	BytesAfter  int64     `json:"bytes_after"`
	Transcripts string    `json:"transcripts"`
}) {
	c.t.Helper()
	data, err := os.ReadFile(filepath.Join(path, "closeout.json"))
	if err != nil {
		c.t.Fatal(err)
	}
	if err := jsonUnmarshal(data, &rec); err != nil {
		c.t.Fatal(err)
	}
	return rec
}

func TestClosingTwiceChangesNothing(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	path, _ := c.finish("demo", testkit.NewRepo(t))
	c.mustCloseout("demo")
	before := listing(t, path)
	c.clock.Advance(time.Hour)
	if ct := c.mustCloseout("demo"); ct.Status != "unchanged" || listing(t, path) != before {
		t.Errorf("second closeout = %+v", ct)
	}
}

func TestTranscriptsAreCompressedAfterThirtyDaysAndDeletedAfterAYearWithTheTotalsKept(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	path, _ := c.finish("demo", testkit.NewRepo(t))
	stats := func() api.TicketStats {
		t.Helper()
		res, err := c.lc.Stats(ctx, api.StatsParams{IDs: []string{"demo"}})
		if err != nil || len(res.Tickets) != 1 {
			t.Fatalf("stats = %+v, %v", res, err)
		}
		return res.Tickets[0]
	}
	want := stats()
	if want.Tokens.Input != 10 || want.Agents[0].Requests != 1 || want.CostUSD != 0.5 {
		t.Fatalf("stats before closeout = %+v", want)
	}
	cfgDir := filepath.Join(path, ".rig-claude", "svc1")
	prices, _ := pricing.Default()
	usageBefore, err := usage.ReadDir(cfgDir, time.Time{}, prices)
	if err != nil {
		t.Fatal(err)
	}
	same := func(when string) {
		t.Helper()
		got := stats()
		if got.Tokens != want.Tokens || got.CostUSD != want.CostUSD || got.AgentSeconds != want.AgentSeconds || got.Agents[0].Requests != want.Agents[0].Requests || strings.Join(got.Agents[0].Models, ",") != strings.Join(want.Agents[0].Models, ",") {
			t.Errorf("%s: stats = %+v, want %+v", when, got, want)
		}
	}

	c.mustCloseout("demo")
	c.clock.Advance(29 * 24 * time.Hour)
	if ct := c.mustCloseout("demo"); ct.Compressed != 0 || !exists(filepath.Join(cfgDir, "projects", "-work", "s.jsonl")) {
		t.Fatalf("29 days on, the transcripts were touched: %+v", ct)
	}

	c.clock.Advance(2 * 24 * time.Hour)
	ct := c.mustCloseout("demo")
	gz := filepath.Join(cfgDir, "projects", "-work", "s.jsonl.gz")
	if ct.Compressed != 1 || ct.Status != "retention" || exists(strings.TrimSuffix(gz, ".gz")) || !exists(gz) {
		t.Fatalf("31 days on: %+v", ct)
	}
	f, _ := os.Open(gz)
	zr, err := gzip.NewReader(f)
	if err != nil {
		t.Fatal(err)
	}
	if body, _ := io.ReadAll(zr); !bytes.Equal(body, []byte(transcript)) {
		t.Errorf("the compressed transcript is %q", body)
	}
	f.Close()
	same("compressed")
	if got, err := usage.ReadDir(cfgDir, time.Time{}, prices); err != nil || got.CostUSD != usageBefore.CostUSD || got.Total.Tokens != usageBefore.Total.Tokens || got.Total.Requests != usageBefore.Total.Requests {
		t.Errorf("rig usage on the compressed directory = %+v, %v; want %+v", got.Total, err, usageBefore.Total)
	}

	c.clock.Advance(340 * 24 * time.Hour) // 371 days after it finished
	if ct := c.mustCloseout("demo"); ct.Deleted != 1 {
		t.Fatalf("a year on: %+v", ct)
	}
	if exists(gz) {
		t.Error("the compressed transcript is still there")
	}
	same("deleted")
	if rec := c.readCloseout(path); rec.Transcripts != "deleted" {
		t.Errorf("closeout.json says transcripts are %q", rec.Transcripts)
	}
	if !exists(filepath.Join(path, "plan.md")) || !exists(filepath.Join(path, "timeline.jsonl")) {
		t.Error("the record was removed with the transcripts")
	}
}

func TestImagesNoOpenTicketUsesAreRemovedButNeverTheNewestOrANonRigImage(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	repo := testkit.NewRepo(t)
	c.finish("done1", repo)
	openPath := c.create("open1", testkit.NewRepo(t))
	_ = openPath
	agent := map[string]string{docker.LabelRole: docker.RoleAgent}
	add := func(ref string, labels map[string]string) {
		c.docker.AddImageInfo(docker.ImageInfo{Ref: ref, Size: 100, Labels: labels})
	}
	add("rig-agent:oldest", agent)
	add("rig-agent:used", agent)
	add("rig-agent:newest", agent)
	add("rig-egress:old", map[string]string{docker.LabelRole: docker.RoleProxy})
	add("rig-egress:new", map[string]string{docker.LabelRole: docker.RoleProxy})
	add("rig-done1-svc1:latest", docker.Labels("done1", "svc1", docker.RoleService))
	add("rig-open1-svc1:latest", docker.Labels("open1", "svc1", docker.RoleService))
	c.docker.AddImage("golang:1.24")
	add("golang:1.23", nil)
	add("postgres:15", map[string]string{"maintainer": "someone"})
	// an older rig-agent image that a container still uses
	if _, err := c.docker.CreateContainer(ctx, docker.ContainerSpec{Name: "uses", Image: "rig-agent:used", Labels: docker.Labels("open1", "svc1", docker.RoleAgent)}); err != nil {
		t.Fatal(err)
	}

	res, err := c.closeout("done1")
	if err != nil {
		t.Fatal(err)
	}
	var removed []string
	for _, i := range res.Images {
		removed = append(removed, i.Ref)
	}
	if got, want := strings.Join(removed, ","), "rig-agent:oldest,rig-done1-svc1:latest,rig-egress:old"; got != want {
		t.Errorf("removed %s, want %s", got, want)
	}
	for _, kept := range []string{"rig-agent:used", "rig-agent:newest", "rig-egress:new", "rig-open1-svc1:latest", "golang:1.24", "golang:1.23", "postgres:15"} {
		if ok, _ := c.docker.ImageExists(ctx, kept); !ok {
			t.Errorf("%s was removed", kept)
		}
	}
	if res.BytesFreed < 300 {
		t.Errorf("freed %d bytes", res.BytesFreed)
	}
}

func TestTheBuildCacheIsCutDownToTheConfiguredCap(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	c.finish("demo", testkit.NewRepo(t))
	c.docker.SetBuildCache(30 << 30)
	res, err := c.closeout("demo")
	if err != nil || res.BuildCache == nil || res.BuildCache.Before != 30<<30 || res.BuildCache.After != 10<<30 {
		t.Fatalf("closeout = %+v, %v", res, err)
	}
	if c.docker.PrunedTo() != 10<<30 {
		t.Errorf("pruned to %d", c.docker.PrunedTo())
	}
}

func TestACheckoutThatStillHoldsWorkBlocksTheCloseout(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	path, checkout := c.finish("demo", testkit.NewRepo(t))
	write(t, filepath.Join(checkout, "unsaved.txt"), "not committed\n")
	_, err := c.closeout("demo")
	var apiErr *api.Error
	if !errors.As(err, &apiErr) || apiErr.Code != api.CodeBlocked {
		t.Fatalf("closeout = %v, want blocked", err)
	}
	if !exists(filepath.Join(checkout, "unsaved.txt")) || exists(filepath.Join(path, "closeout.json")) || !exists(filepath.Join(path, ".rig-claude", "svc1", "plugins")) {
		t.Error("a blocked closeout removed something")
	}
}

func TestAllDoneClosesFinishedTicketsAndLeavesOpenOnesAndClosedOnes(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	c.finish("done1", testkit.NewRepo(t))
	c.finish("done2", testkit.NewRepo(t))
	c.create("open1", testkit.NewRepo(t))
	c.mustCloseout("done1")

	res, err := c.lc.Closeout(ctx, api.CloseoutParams{AllDone: true})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, ct := range res.Tickets {
		got[ct.ID] = ct.Status
	}
	if len(got) != 2 || got["done1"] != "unchanged" || got["done2"] != "closed" {
		t.Errorf("tickets = %v", got)
	}
	if exists(filepath.Join(c.dir, "open1", "closeout.json")) {
		t.Error("an open ticket was closed out")
	}
	if _, err := c.lc.Closeout(ctx, api.CloseoutParams{AllDone: true, ID: "done1"}); err == nil {
		t.Error("an id with all_done was accepted")
	}
}

func TestStoppingADoneTicketClosesItOutButStoppingAnOpenOneDoesNot(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	path, checkout := c.finish("done1", testkit.NewRepo(t))
	openPath := c.create("open1", testkit.NewRepo(t))
	c.mustStart("open1", "")

	res, err := c.lc.Stop(ctx, api.TicketStopParams{ID: "done1"})
	if err != nil || res.Closeout == nil || res.Closeout.Status != "closed" {
		t.Fatalf("stop of a done ticket = %+v, %v", res, err)
	}
	if exists(checkout) || !exists(filepath.Join(path, "closeout.json")) || exists(filepath.Join(path, ".rig-claude", "svc1", "cache")) {
		t.Error("stopping a done ticket left it open")
	}
	res, err = c.lc.Stop(ctx, api.TicketStopParams{ID: "open1"})
	if err != nil || res.Closeout != nil || exists(filepath.Join(openPath, "closeout.json")) {
		t.Errorf("stop of an open ticket = %+v, %v", res, err)
	}
}

func TestStopAbandonStopsAndClosesATicketThatWasNeverFinished(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	repo := testkit.NewRepo(t)
	path := c.create("demo", repo)
	started := c.mustStart("demo", "")
	sha := commitAt(t, started.Checkouts[0].Path, "work.txt", "work\n")
	write(t, filepath.Join(path, ".rig-claude", "svc1", "plugins", "p"), "x")

	res, err := c.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Abandon: true})
	if err != nil || res.Closeout == nil {
		t.Fatalf("stop --abandon = %+v, %v", res, err)
	}
	if tip := branchTip(repo, "rig/demo/svc1"); tip != sha {
		t.Errorf("the abandoned work is not on its branch: %q", tip)
	}
	if st := c.state("demo"); st.AbandonedAt == nil || st.Phase == domain.PhaseDone {
		t.Errorf("state = %+v", st)
	}
	if exists(started.Checkouts[0].Path) || exists(filepath.Join(path, ".rig-claude", "svc1", "plugins")) || !exists(filepath.Join(path, "closeout.json")) {
		t.Error("the abandoned ticket was not closed out")
	}
	if _, err := c.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Abandon: true, Discard: true}); err == nil {
		t.Error("abandon with discard was accepted")
	}
}

func TestAbandonWithUncommittedWorkIsBlockedUnlessForced(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	path := c.create("demo", testkit.NewRepo(t))
	started := c.mustStart("demo", "")
	write(t, filepath.Join(started.Checkouts[0].Path, "wip.txt"), "wip\n")
	if _, err := c.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Abandon: true}); err == nil {
		t.Fatal("abandon discarded uncommitted work")
	}
	if !exists(started.Checkouts[0].Path) || exists(filepath.Join(path, "closeout.json")) || c.state("demo").AbandonedAt != nil {
		t.Error("a blocked abandon changed the ticket")
	}
	if res, err := c.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Abandon: true, Force: true}); err != nil || res.Closeout == nil {
		t.Errorf("forced abandon = %+v, %v", res, err)
	}
}

func jsonUnmarshal(data []byte, v any) error { return json.Unmarshal(data, v) }

func TestAbandoningAFinishedTicketDoesNotMoveItsFinishTime(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	path, _ := c.finish("done1", testkit.NewRepo(t))
	if _, err := c.lc.Stop(ctx, api.TicketStopParams{ID: "done1"}); err != nil {
		t.Fatal(err)
	}
	c.clock.Advance(40 * 24 * time.Hour)
	if _, err := c.lc.Stop(ctx, api.TicketStopParams{ID: "done1", Abandon: true}); err != nil {
		t.Fatal(err)
	}
	if c.state("done1").AbandonedAt != nil {
		t.Error("a done ticket was marked abandoned")
	}
	// the stop closed it again, 40 days after it finished (not after the abandon)
	if !exists(filepath.Join(path, ".rig-claude", "svc1", "projects", "-work", "s.jsonl.gz")) {
		t.Error("the transcript was not gzipped 40 days after the ticket finished")
	}

	c.create("open1", testkit.NewRepo(t))
	c.mustStart("open1", "")
	if _, err := c.lc.Stop(ctx, api.TicketStopParams{ID: "open1", Abandon: true}); err != nil {
		t.Fatal(err)
	}
	first := *c.state("open1").AbandonedAt
	c.clock.Advance(time.Hour)
	if _, err := c.lc.Stop(ctx, api.TicketStopParams{ID: "open1", Abandon: true}); err != nil {
		t.Fatal(err)
	}
	if got := c.state("open1").AbandonedAt; got == nil || !got.Equal(first) {
		t.Errorf("abandoned_at moved from %v to %v", first, got)
	}
}

func TestDeletingOldTranscriptsKeepsTheSettingsAndASnapshotSurvivesAFailedDelete(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	path, _ := c.finish("demo", testkit.NewRepo(t))
	cfg := filepath.Join(path, ".rig-claude", "svc1")
	write(t, filepath.Join(cfg, "projects", "-work", "other.jsonl"), transcript)
	c.mustCloseout("demo")
	stats := func() api.TicketStats {
		res, err := c.lc.Stats(ctx, api.StatsParams{IDs: []string{"demo"}})
		if err != nil {
			t.Fatal(err)
		}
		return res.Tickets[0]
	}
	want := stats().Tokens

	c.clock.Advance(400 * 24 * time.Hour)
	removed := 0
	c.lc.SetRemoveFile(func(p string) error {
		if removed++; removed == 2 {
			return errors.New("disk on fire")
		}
		return os.Remove(p)
	})
	if ct := c.mustCloseoutAny("demo"); ct.Status != "failed" {
		t.Fatalf("closeout = %+v, want the failed delete reported", ct)
	}
	if got := stats().Tokens; got != want {
		t.Errorf("tokens after a half-done delete = %+v, want %+v", got, want)
	}
	c.lc.SetRemoveFile(os.Remove)
	if ct := c.mustCloseout("demo"); ct.Deleted != 1 {
		t.Errorf("the retry = %+v, want it to delete what was left", ct)
	}
	if got := stats().Tokens; got != want {
		t.Errorf("tokens after the retry = %+v, want %+v", got, want)
	}
	if !exists(filepath.Join(cfg, "settings.json")) {
		t.Error("the agent's settings were deleted with the transcripts")
	}
	if exists(filepath.Join(cfg, "projects", "-work")) {
		t.Error("the emptied transcript directory is still there")
	}
}

func (c *closeFixture) mustCloseoutAny(id string) api.CloseoutTicket {
	c.t.Helper()
	res, err := c.closeout(id)
	var apiErr *api.Error
	if errors.As(err, &apiErr) {
		return api.CloseoutTicket{ID: id, Status: "failed", Error: apiErr.Message}
	}
	if err != nil || len(res.Tickets) != 1 {
		c.t.Fatalf("closeout = %+v, %v", res, err)
	}
	return res.Tickets[0]
}

func TestAllDoneReportsATicketItCouldNotRead(t *testing.T) {
	t.Parallel()
	c := newCloseFixture(t)
	c.finish("done1", testkit.NewRepo(t))
	write(t, filepath.Join(c.dir, "broken", "state.json"), "{not json")
	res, err := c.lc.Closeout(ctx, api.CloseoutParams{AllDone: true})
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, ct := range res.Tickets {
		got[ct.ID] = ct.Status
	}
	if got["done1"] != "closed" || got["broken"] != "failed" {
		t.Errorf("tickets = %v", got)
	}
}
