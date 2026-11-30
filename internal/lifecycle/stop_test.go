package lifecycle_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/charlesrobsampson/rig/internal/api"
	"github.com/charlesrobsampson/rig/internal/docker"
	"github.com/charlesrobsampson/rig/internal/domain"
	"github.com/charlesrobsampson/rig/internal/git"
	"github.com/charlesrobsampson/rig/internal/registry"
	"github.com/charlesrobsampson/rig/internal/testkit"
)

func (f *fixture) stop(id string, force, keep bool) (api.TicketStopResult, error) {
	return f.lc.Stop(ctx, api.TicketStopParams{ID: id, Force: force, KeepCheckouts: keep})
}

func (f *fixture) mustStop(id string, force, keep bool) api.TicketStopResult {
	f.t.Helper()
	res, err := f.stop(id, force, keep)
	if err != nil {
		f.t.Fatal(err)
	}
	return res
}

func commitAt(t *testing.T, dir, file, content string) string {
	t.Helper()
	if err := os.WriteFile(filepath.Join(dir, file), []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	testkit.RunGit(t, dir, "add", file)
	testkit.RunGit(t, dir, "commit", "-q", "-m", "work on "+file)
	return testkit.RunGit(t, dir, "rev-parse", "HEAD")
}

func branchTip(repo *testkit.Repo, branch string) string {
	out, err := git.Trusted().Run(ctx, repo.Dir, "rev-parse", "--verify", "--quiet", "refs/heads/"+branch)
	if err != nil {
		return ""
	}
	return out
}

func details(t *testing.T, err error) []string {
	t.Helper()
	var e *api.Error
	if !errors.As(err, &e) || e.Code != api.CodeBlocked {
		t.Fatalf("error = %v, want a blocked error", err)
	}
	return e.Details
}

func TestStopRemovesCheckoutsAndRecordsIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t), testkit.NewRepo(t))
	started := f.mustStart("demo", "")
	f.events()

	res := f.mustStop("demo", false, false)
	for _, co := range started.Checkouts {
		if exists(co.Path) {
			t.Errorf("%s still exists after stop", co.Path)
		}
	}
	if len(res.Services) != 2 || !res.Services[0].Removed || !res.Services[1].Removed {
		t.Errorf("services = %+v", res.Services)
	}
	st := f.state("demo")
	for _, svc := range []string{"svc1", "svc2"} {
		if got := st.Services[svc]; got.Status != domain.ServiceStopped || got.Checkout.Path != "" || got.Checkout.Kind != "" {
			t.Errorf("state for %s = %+v", svc, got)
		}
	}
	if res.Summary.Services[0].Status != domain.ServiceStopped {
		t.Errorf("summary = %+v", res.Summary)
	}
	var types []string
	for _, ev := range f.events() {
		types = append(types, string(ev.Type)+"/"+ev.Service)
	}
	if want := "service.status/svc1,service.status/svc2,ticket.stopped/"; strings.Join(types, ",") != want {
		t.Errorf("events = %v, want %s", types, want)
	}
}

func TestStopImportsACloneBeforeDeletingIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	repo := testkit.NewRepo(t)
	f.create("demo", repo)
	started := f.mustStart("demo", "")
	sha := commitAt(t, started.Checkouts[0].Path, "work.txt", "the agent's work\n")
	if branchTip(repo, "rig/demo/svc1") != "" {
		t.Fatal("the branch reached the main repo before stop")
	}

	res := f.mustStop("demo", false, false)
	if tip := branchTip(repo, "rig/demo/svc1"); tip != sha {
		t.Errorf("main repo's branch is at %q, want the clone's commit %q", tip, sha)
	}
	if !res.Services[0].Imported || !res.Services[0].Removed {
		t.Errorf("services = %+v", res.Services)
	}
	if exists(started.Checkouts[0].Path) {
		t.Error("the clone was not removed")
	}
}

func TestStopKeepsAWorktreesBranch(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxHost)
	repo := testkit.NewRepo(t)
	f.create("demo", repo)
	started := f.mustStart("demo", "")
	sha := commitAt(t, started.Checkouts[0].Path, "work.txt", "work\n")

	res := f.mustStop("demo", false, false)
	if branchTip(repo, "rig/demo/svc1") != sha {
		t.Error("the worktree's branch lost its commit")
	}
	if res.Services[0].Imported || !res.Services[0].Removed {
		t.Errorf("services = %+v; a worktree has nothing to import", res.Services)
	}
	if out := repo.Git("worktree", "list"); strings.Contains(out, started.Checkouts[0].Path) {
		t.Errorf("the main repo still lists the worktree:\n%s", out)
	}
}

func TestUncommittedWorkBlocksTheWholeStopAndNamesTheService(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		dirty  func(t *testing.T, dir string)
		detail string
	}{
		{"a modified file", func(t *testing.T, dir string) {
			os.WriteFile(filepath.Join(dir, "README.md"), []byte("edited\n"), 0o644)
		}, "1 modified file(s)"},
		{"an untracked file", func(t *testing.T, dir string) { os.WriteFile(filepath.Join(dir, "scratch.txt"), []byte("x"), 0o644) }, "1 untracked file(s)"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t, domain.SandboxContainer)
			f.create("demo", testkit.NewRepo(t), testkit.NewRepo(t))
			started := f.mustStart("demo", "")
			tt.dirty(t, started.Checkouts[1].Path) // only svc2 is dirty
			before := f.state("demo")
			f.events()

			_, err := f.stop("demo", false, false)
			d := details(t, err)
			if len(d) != 1 || !strings.HasPrefix(d[0], "svc2:") || !strings.Contains(d[0], tt.detail) {
				t.Errorf("details = %v, want exactly svc2's work listed (%s)", d, tt.detail)
			}
			for _, co := range started.Checkouts {
				if !exists(co.Path) {
					t.Errorf("%s was removed although the stop was refused: it must be all or nothing", co.Path)
				}
			}
			if after := f.state("demo"); after.Services["svc1"].Status != before.Services["svc1"].Status || after.Services["svc1"].Checkout.Path == "" {
				t.Errorf("a refused stop changed the state: %+v", after.Services["svc1"])
			}
			if evs := f.events(); len(evs) != 0 {
				t.Errorf("a refused stop published %d event(s)", len(evs))
			}
		})
	}
}

func TestForceDiscardsUncommittedWork(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t))
	started := f.mustStart("demo", "")
	os.WriteFile(filepath.Join(started.Checkouts[0].Path, "scratch.txt"), []byte("lost"), 0o644)

	if _, err := f.stop("demo", false, false); err == nil {
		t.Fatal("the unforced stop should have been refused")
	}
	f.mustStop("demo", true, false)
	if exists(started.Checkouts[0].Path) {
		t.Error("a forced stop left the checkout")
	}
}

func TestAnImportThatFailsBlocksTheStop(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	repo := testkit.NewRepo(t)
	f.create("demo", repo)
	started := f.mustStart("demo", "")
	commitAt(t, started.Checkouts[0].Path, "clone.txt", "from the clone\n")
	// The main repo's branch moved on without the clone's commit.
	repo.Git("checkout", "-q", "-b", "rig/demo/svc1", "main")
	diverged := repo.Commit("main-side.txt", "x\n", "diverge")
	repo.Git("checkout", "-q", "main")

	_, err := f.stop("demo", false, false)
	d := details(t, err)
	if len(d) != 1 || !strings.HasPrefix(d[0], "svc1:") || !strings.Contains(d[0], "not imported") || !strings.Contains(d[0], "non-fast-forward") {
		t.Errorf("details = %v, want svc1's failed import explained", d)
	}
	if !exists(started.Checkouts[0].Path) {
		t.Error("the clone was removed although its commit could not be imported")
	}

	t.Run("force discards the commits but never overwrites the main branch", func(t *testing.T) {
		f.mustStop("demo", true, false)
		if exists(started.Checkouts[0].Path) {
			t.Error("the forced stop left the checkout")
		}
		if tip := branchTip(repo, "rig/demo/svc1"); tip != diverged {
			t.Errorf("a forced stop rewrote the main repo's branch: %q, want %q", tip, diverged)
		}
	})
}

func TestKeepCheckoutsImportsAndStopsButLeavesTheDirectories(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	repo := testkit.NewRepo(t)
	f.create("demo", repo)
	started := f.mustStart("demo", "")
	sha := commitAt(t, started.Checkouts[0].Path, "work.txt", "x\n")
	os.WriteFile(filepath.Join(started.Checkouts[0].Path, "wip.txt"), []byte("uncommitted"), 0o644)

	res := f.mustStop("demo", false, true) // uncommitted work does not block: nothing is deleted
	if !exists(started.Checkouts[0].Path) || res.Services[0].Removed || !res.Services[0].Imported {
		t.Errorf("services = %+v; the directory must stay and the commits must still be imported", res.Services)
	}
	if branchTip(repo, "rig/demo/svc1") != sha {
		t.Error("the commits were not imported")
	}
	if got := f.state("demo").Services["svc1"]; got.Status != domain.ServiceStopped || got.Checkout.Path != started.Checkouts[0].Path {
		t.Errorf("state = %+v; the service is stopped but its checkout is still recorded", got)
	}
}

func TestStopThenStartKeepsTheWork(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	repo := testkit.NewRepo(t)
	f.create("demo", repo)
	first := f.mustStart("demo", "")
	sha := commitAt(t, first.Checkouts[0].Path, "work.txt", "x\n")
	f.mustStop("demo", false, false)

	second := f.mustStart("demo", "")
	if !second.Checkouts[0].Created {
		t.Error("the checkout should be created again")
	}
	if head := testkit.RunGit(t, second.Checkouts[0].Path, "rev-parse", "HEAD"); head != sha {
		t.Errorf("restarted at %q, want the imported commit %q: stop and start must not lose work", head, sha)
	}
	if got := f.state("demo").Services["svc1"].Status; got != domain.ServiceProvisioned {
		t.Errorf("status = %s after restarting", got)
	}
}

func TestStopToleratesACheckoutDeletedByHand(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t))
	started := f.mustStart("demo", "")
	os.RemoveAll(started.Checkouts[0].Path)

	res := f.mustStop("demo", false, false)
	if !res.Services[0].Removed {
		t.Errorf("services = %+v", res.Services)
	}
	if got := f.state("demo").Services["svc1"]; got.Status != domain.ServiceStopped || got.Checkout.Path != "" {
		t.Errorf("state = %+v", got)
	}
}

func TestStopNeverDeletesAnUnrecognizableDirectory(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t))
	started := f.mustStart("demo", "")
	path := started.Checkouts[0].Path
	os.RemoveAll(path)
	os.MkdirAll(path, 0o755)
	os.WriteFile(filepath.Join(path, "precious.txt"), []byte("someone else's files"), 0o644)

	for _, force := range []bool{false, true} {
		_, err := f.stop("demo", force, false)
		if d := details(t, err); len(d) != 1 || !strings.Contains(d[0], "svc1") || !strings.Contains(d[0], "not a clone checkout") {
			t.Errorf("force=%v: details = %v", force, d)
		}
		if got, _ := os.ReadFile(filepath.Join(path, "precious.txt")); string(got) != "someone else's files" {
			t.Errorf("force=%v: the files were touched", force)
		}
	}
}

func TestStopErrors(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	f.create("fresh", testkit.NewRepo(t)) // created, never started
	f.create("again", testkit.NewRepo(t))
	f.mustStart("again", "")
	f.mustStop("again", false, false)

	tests := []struct {
		name string
		id   string
		code api.ErrorCode
		text string
	}{
		{"a ticket that was never started", "fresh", api.CodeConflict, "nothing to stop"},
		{"an unknown ticket", "nope", api.CodeNotFound, "nope"},
		{"an invalid id", "../etc", api.CodeInvalid, "ticket id"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := f.stop(tt.id, false, false)
			var e *api.Error
			if !errors.As(err, &e) || e.Code != tt.code || !strings.Contains(e.Message, tt.text) {
				t.Errorf("error = %v, want %s mentioning %q", err, tt.code, tt.text)
			}
		})
	}
}

func TestAStopThatLeavesSomethingBehindSaysSo(t *testing.T) {
	t.Parallel()
	f, dk, _ := agentsFixture(t, nil)
	f.create("demo", testkit.NewRepo(t))
	f.mustStart("demo", domain.SandboxContainer)
	dk.AddImage("img")
	// a container of the ticket that something starts again while the stop runs
	if _, err := dk.CreateContainer(ctx, docker.ContainerSpec{Name: "rig-demo-extra", Image: "img", Labels: docker.Labels("demo", "", docker.RoleAgent)}); err != nil {
		t.Fatal(err)
	}
	dk.Keep("rig-demo-extra")
	_, err := f.stop("demo", false, false)
	var e *api.Error
	if !errors.As(err, &e) || !strings.Contains(strings.Join(e.Details, "; "), "rig-demo-extra") {
		t.Errorf("stop = %v, want an error naming what is still there", err)
	}
}

func TestDiscardThrowsTheWorkAwayInsteadOfImportingIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	repo := testkit.NewRepo(t)
	f.create("demo", repo)
	started := f.mustStart("demo", "")
	commitAt(t, started.Checkouts[0].Path, "work.txt", "throwaway\n")
	f.mustStop("demo", false, true) // an earlier stop already imported the branch
	if branchTip(repo, "rig/demo/svc1") == "" {
		t.Fatal("setup: the branch was not imported")
	}
	os.WriteFile(filepath.Join(started.Checkouts[0].Path, "scratch.txt"), []byte("uncommitted\n"), 0o644)
	commitAt(t, started.Checkouts[0].Path, "more.txt", "more\n")

	res, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	if err != nil {
		t.Fatal(err)
	}
	if branchTip(repo, "rig/demo/svc1") != "" {
		t.Error("the ticket's branch is still in the main repository")
	}
	if exists(started.Checkouts[0].Path) {
		t.Error("the checkout was not removed")
	}
	if s := res.Services[0]; s.Imported || !s.Removed || !s.BranchDeleted {
		t.Errorf("services = %+v", res.Services)
	}
	if _, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true, KeepCheckouts: true}); err == nil {
		t.Error("discard with keep-checkouts was accepted")
	}
}

func TestDiscardNeverDeletesTheBranchTheMainRepositoryHasCheckedOut(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	repo := testkit.NewRepo(t)
	f.create("demo", repo)
	started := f.mustStart("demo", "")
	commitAt(t, started.Checkouts[0].Path, "work.txt", "x\n")
	f.mustStop("demo", false, true)
	repo.Git("checkout", "-q", "rig/demo/svc1")
	res, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	if err != nil || res.Services[0].BranchDeleted || branchTip(repo, "rig/demo/svc1") == "" {
		t.Errorf("stop = %+v, %v; the checked-out branch must stay", res.Services, err)
	}
}

func TestDiscardArchivesTheTicketDirectoryAndFreesTheID(t *testing.T) {
	f := newFixture(t, domain.SandboxContainer)
	repo := testkit.NewRepo(t)
	f.create("demo", repo)
	f.mustStart("demo", "")
	if _, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true}); err != nil {
		t.Fatal(err)
	}
	archive := filepath.Join(f.dir, "demo"+domain.DiscardedMarker+epoch.UTC().Format("20060102T150405Z"))
	if !exists(filepath.Join(archive, "state.json")) || !exists(filepath.Join(archive, "ticket.yaml")) {
		t.Fatalf("the old record is not archived at %s", archive)
	}
	if exists(filepath.Join(f.dir, "demo")) {
		t.Fatal("the ticket directory is still there")
	}
	if _, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo"}); err == nil {
		t.Error("the discarded ticket still answers to its id")
	}
	// The id can be created, started and discarded again; the second archive does not clash.
	f.create("demo", repo)
	f.mustStart("demo", "")
	if _, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true}); err != nil {
		t.Fatal(err)
	}
	if !exists(archive + "-2") {
		t.Error("the second archive at the same time did not get a -2 suffix")
	}
}

func TestAStopWithoutDiscardKeepsTheDirectory(t *testing.T) {
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t))
	f.mustStart("demo", "")
	f.mustStop("demo", false, false)
	if !exists(filepath.Join(f.dir, "demo", "state.json")) {
		t.Error("a plain stop archived the ticket")
	}
	entries, _ := os.ReadDir(f.dir)
	for _, e := range entries {
		if strings.Contains(e.Name(), domain.DiscardedMarker) {
			t.Errorf("unexpected archive %s", e.Name())
		}
	}
}

func TestDiscardOfAnAlreadyStoppedTicketStillArchives(t *testing.T) {
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t))
	f.mustStart("demo", "")
	f.mustStop("demo", false, false)
	if _, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true}); err != nil {
		t.Fatal(err)
	}
	if exists(filepath.Join(f.dir, "demo")) {
		t.Error("the stopped ticket was not archived by a discard")
	}
}

func TestListingAndScansIgnoreArchives(t *testing.T) {
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t))
	f.mustStart("demo", "")
	if _, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true}); err != nil {
		t.Fatal(err)
	}
	list, err := registry.New(f.dir, f.states).List()
	if err != nil || len(list) != 0 {
		t.Fatalf("list = %v, %v; an archive must not be a ticket", list, err)
	}
}

func TestDiscardReportsWhereTheTicketWent(t *testing.T) {
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t))
	f.mustStart("demo", "")
	res, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	if err != nil {
		t.Fatal(err)
	}
	if want := filepath.Join(f.dir, "demo"+domain.DiscardedMarker+epoch.UTC().Format("20060102T150405Z")); res.Archive != want {
		t.Errorf("archive = %q, want %q", res.Archive, want)
	}
	f.create("demo", testkit.NewRepo(t))
	f.mustStart("demo", "")
	if plain := f.mustStop("demo", false, false); plain.Archive != "" {
		t.Errorf("a plain stop reported an archive: %q", plain.Archive)
	}
}

func TestDiscardThatCannotRemoveACheckoutDoesNotArchive(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Skip("a directory the owner cannot write cannot be built as root")
	}
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t))
	started := f.mustStart("demo", "")
	locked := filepath.Join(started.Checkouts[0].Path, "locked")
	os.MkdirAll(locked, 0o700)
	os.WriteFile(filepath.Join(locked, "f"), []byte("x"), 0o600)
	os.Chmod(locked, 0o500) // its file cannot be unlinked
	t.Cleanup(func() { os.Chmod(locked, 0o700) })

	_, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	var e *api.Error
	if !errors.As(err, &e) || e.Code != api.CodeInternal || !strings.Contains(e.Message, "checkouts could not be removed") {
		t.Fatalf("error = %v, want the checkout failure", err)
	}
	if !exists(filepath.Join(f.dir, "demo", "state.json")) {
		t.Error("the ticket was archived although a checkout is still there")
	}
	entries, _ := os.ReadDir(f.dir)
	for _, en := range entries {
		if strings.Contains(en.Name(), domain.DiscardedMarker) {
			t.Errorf("unexpected archive %s", en.Name())
		}
	}
}

func TestDiscardWhoseRenameFailsKeepsTheTicketAndARetryCompletes(t *testing.T) {
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t))
	f.mustStart("demo", "")
	f.lc.SetRename(func(string, string) error { return errors.New("disk on fire") })
	_, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	var e *api.Error
	if !errors.As(err, &e) || e.Code != api.CodeInternal || !strings.Contains(e.Message, "disk on fire") {
		t.Fatalf("error = %v, want internal naming the cause", err)
	}
	if !exists(filepath.Join(f.dir, "demo", "state.json")) {
		t.Fatal("the ticket is gone although it was not archived")
	}
	f.lc.SetRename(os.Rename)
	res, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	if err != nil {
		t.Fatalf("the retry: %v", err)
	}
	if !exists(res.Archive) || exists(filepath.Join(f.dir, "demo")) {
		t.Errorf("the retry did not archive: %+v", res)
	}
}

func TestDiscardOfATicketThatWasNeverStartedArchivesItAndFreesTheID(t *testing.T) {
	f := newFixture(t, domain.SandboxContainer)
	repo := testkit.NewRepo(t)
	f.create("demo", repo)
	// A plain stop still has nothing to do, and says so.
	if _, err := f.stop("demo", false, false); err == nil || !strings.Contains(err.Error(), "nothing to stop") {
		t.Fatalf("plain stop of a never started ticket: %v", err)
	}
	res, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	if err != nil {
		t.Fatal(err)
	}
	if !exists(filepath.Join(res.Archive, "ticket.yaml")) || exists(filepath.Join(f.dir, "demo")) {
		t.Fatalf("the never started ticket was not archived: %+v", res)
	}
	f.create("demo", repo) // the id is free again
	f.mustStart("demo", "")
}

// breakTicket makes the ticket's ticket.yaml fail validation (a review of several
// services without review.of), as jybe once did, or unreadable when garbage is set.
func (f *fixture) breakTicket(id string, garbage bool) {
	f.t.Helper()
	path := filepath.Join(f.dir, id, "ticket.yaml")
	data, err := os.ReadFile(path)
	if err != nil {
		f.t.Fatal(err)
	}
	if garbage {
		data = []byte("id: [unclosed\n")
	} else {
		data = append(data, "review: {}\n"...)
	}
	if err := os.WriteFile(path, data, 0o644); err != nil {
		f.t.Fatal(err)
	}
}

func TestDiscardWorksOnATicketWhoseYAMLFailsValidation(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	repo1, repo2 := testkit.NewRepo(t), testkit.NewRepo(t)
	f.create("demo", repo1, repo2)
	started := f.mustStart("demo", "")
	f.breakTicket("demo", false)

	if _, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo"}); err == nil || !strings.Contains(err.Error(), "review.of") {
		t.Fatalf("plain stop = %v, want the validation error", err)
	}
	if !exists(filepath.Join(f.dir, "demo")) {
		t.Fatal("a refused stop archived the ticket")
	}

	res, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Ignored) != 1 || !strings.Contains(res.Ignored[0], "review.of") || res.Unreadable != "" {
		t.Errorf("ignored = %v, unreadable = %q", res.Ignored, res.Unreadable)
	}
	if res.Archive == "" || !exists(filepath.Join(res.Archive, "ticket.yaml")) || exists(filepath.Join(f.dir, "demo")) {
		t.Errorf("the ticket was not archived: %q", res.Archive)
	}
	for _, c := range started.Checkouts {
		if exists(c.Path) {
			t.Errorf("checkout %s was not removed", c.Path)
		}
	}
	if branchTip(repo1, "rig/demo/svc1") != "" {
		t.Error("the branch was not deleted")
	}
	f.create("demo", repo1) // the id is free again
}

func TestDiscardOfAStartedTicketWhoseYAMLCannotBeReadSweepsContainersAndKeepsCheckouts(t *testing.T) {
	t.Parallel()
	f, dk, _ := agentsFixture(t, nil)
	f.create("demo", testkit.NewRepo(t))
	started := f.mustStart("demo", domain.SandboxContainer)
	dk.AddImage("img")
	if _, err := dk.CreateContainer(ctx, docker.ContainerSpec{Name: "rig-demo-extra", Image: "img", Labels: docker.Labels("demo", "", docker.RoleAgent)}); err != nil {
		t.Fatal(err)
	}
	f.breakTicket("demo", true)
	if _, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo"}); err == nil {
		t.Fatal("plain stop accepted unreadable yaml")
	}
	res, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	if err != nil {
		t.Fatal(err)
	}
	if res.Unreadable == "" || len(res.Ignored) != 0 {
		t.Errorf("unreadable = %q, ignored = %v", res.Unreadable, res.Ignored)
	}
	if !exists(filepath.Join(res.Archive, "ticket.yaml")) || exists(filepath.Join(f.dir, "demo")) {
		t.Errorf("the ticket was not archived: %q", res.Archive)
	}
	// The checkout lives inside the ticket directory, so it is kept in the archive.
	checkout := started.Checkouts[0].Path
	if rel, err := filepath.Rel(filepath.Join(f.dir, "demo"), checkout); err != nil || strings.HasPrefix(rel, "..") {
		t.Fatalf("setup: checkout %s is not inside the ticket directory", checkout)
	} else if !exists(filepath.Join(res.Archive, rel)) {
		t.Error("a checkout that cannot be found through ticket.yaml was removed")
	}
	if _, err := dk.InspectContainer(ctx, "rig-demo-extra"); err == nil {
		t.Error("the ticket's container was not swept")
	}
}

func TestDiscardOfAnUnreadableTicketThatNeverStartedArchivesIt(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t))
	f.breakTicket("demo", true)
	res, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	if err != nil || res.Unreadable == "" || !exists(filepath.Join(res.Archive, "ticket.yaml")) {
		t.Errorf("res = %+v, err = %v", res, err)
	}
}

func TestDiscardNeverDeletesABranchOfAServiceWithAnInvalidRepo(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	repo := testkit.NewRepo(t)
	f.create("demo", repo)
	started := f.mustStart("demo", "")
	commitAt(t, started.Checkouts[0].Path, "work.txt", "x\n")
	f.mustStop("demo", false, true)
	if branchTip(repo, "rig/demo/svc1") == "" {
		t.Fatal("setup: the branch was not imported")
	}
	yamlPath := filepath.Join(f.dir, "demo", "ticket.yaml")
	data, err := os.ReadFile(yamlPath)
	if err != nil {
		t.Fatal(err)
	}
	relative := strings.ReplaceAll(string(data), repo.Dir, "../elsewhere")
	if relative == string(data) {
		t.Fatal("setup: the repo is not in ticket.yaml")
	}
	if err := os.WriteFile(yamlPath, []byte(relative), 0o644); err != nil {
		t.Fatal(err)
	}
	res, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	if err != nil {
		t.Fatal(err)
	}
	if len(res.Ignored) < 2 || len(res.Services) != 0 || branchTip(repo, "rig/demo/svc1") == "" {
		t.Errorf("ignored = %v, services = %+v", res.Ignored, res.Services)
	}
	if !exists(res.Archive) {
		t.Error("the ticket was not archived")
	}
}

func TestDiscardOfAValidTicketIgnoresNothing(t *testing.T) {
	t.Parallel()
	f := newFixture(t, domain.SandboxContainer)
	f.create("demo", testkit.NewRepo(t))
	f.mustStart("demo", "")
	res, err := f.lc.Stop(ctx, api.TicketStopParams{ID: "demo", Discard: true})
	if err != nil || len(res.Ignored) != 0 || res.Unreadable != "" {
		t.Errorf("res = %+v, err = %v", res, err)
	}
}
