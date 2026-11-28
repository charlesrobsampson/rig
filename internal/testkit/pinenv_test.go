package testkit

import "testing"

// After PinGitEnv, NewRepo must not call t.Setenv, which would panic in a parallel test.
func TestNewRepoWorksInAParallelTestOnceTheGitEnvIsPinned(t *testing.T) {
	PinGitEnv()
	t.Parallel()
	r := NewRepo(t)
	if r.Git("rev-parse", "--abbrev-ref", "HEAD") != "main" {
		t.Error("the repository is not on main")
	}
}
