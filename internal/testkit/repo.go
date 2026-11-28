package testkit

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// Repo is a throwaway git repository on a real filesystem. Tests exercise real git
// (docs: process.md §4), so NewRepo pins the environment to make it deterministic:
// no user or system config, a fixed identity, and fixed commit dates.
type Repo struct {
	t   *testing.T
	Dir string
}

var gitEnv = map[string]string{
	"GIT_CONFIG_GLOBAL":   os.DevNull,
	"GIT_CONFIG_NOSYSTEM": "1",
	"GIT_AUTHOR_NAME":     "Rig Test",
	"GIT_AUTHOR_EMAIL":    "test@rig.invalid",
	"GIT_COMMITTER_NAME":  "Rig Test",
	"GIT_COMMITTER_EMAIL": "test@rig.invalid",
	"GIT_AUTHOR_DATE":     "2026-01-01T00:00:00Z",
	"GIT_COMMITTER_DATE":  "2026-01-01T00:00:00Z",
	// git starts maintenance in the background after commit and fetch; it can
	// still be writing when the test's temp dir is removed.
	"GIT_CONFIG_COUNT":   "2",
	"GIT_CONFIG_KEY_0":   "maintenance.auto",
	"GIT_CONFIG_VALUE_0": "false",
	"GIT_CONFIG_KEY_1":   "gc.auto",
	"GIT_CONFIG_VALUE_1": "0",
}

var gitEnvPinned atomic.Bool

// PinGitEnv pins git's environment for the whole test process. A package whose tests run in
// parallel calls it once from TestMain: t.Setenv cannot be used with t.Parallel.
func PinGitEnv() {
	for k, v := range gitEnv {
		os.Setenv(k, v)
	}
	gitEnvPinned.Store(true)
}

func pinGitEnv(t *testing.T) {
	t.Helper()
	if gitEnvPinned.Load() {
		return
	}
	for k, v := range gitEnv {
		t.Setenv(k, v)
	}
}

// NewRepo creates a repository on branch main with one commit.
func NewRepo(t *testing.T) *Repo {
	t.Helper()
	pinGitEnv(t)
	r := &Repo{t: t, Dir: RealTempDir(t)}
	r.Git("init", "-q", "-b", "main")
	// Also in the repo itself: the hardened runner drops git variables from the environment.
	r.Git("config", "maintenance.auto", "false")
	r.Git("config", "gc.auto", "0")
	r.Commit("README.md", "# test repo\n", "initial commit")
	return r
}

// RealTempDir is t.TempDir with symlinks resolved, because git reports real paths
// (on macOS /var is a link to /private/var) and tests compare against them.
func RealTempDir(t *testing.T) string {
	t.Helper()
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

// Git runs git in the repository and returns trimmed stdout, failing the test on error.
func (r *Repo) Git(args ...string) string {
	r.t.Helper()
	return RunGit(r.t, r.Dir, args...)
}

func RunGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %s (in %s): %v\n%s", strings.Join(args, " "), dir, err, out)
	}
	return strings.TrimSpace(string(out))
}

func (r *Repo) WriteFile(rel, content string) {
	r.t.Helper()
	path := filepath.Join(r.Dir, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		r.t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		r.t.Fatal(err)
	}
}

// Commit writes a file, commits it, and returns the new commit's id.
func (r *Repo) Commit(rel, content, message string) string {
	r.t.Helper()
	r.WriteFile(rel, content)
	r.Git("add", rel)
	r.Git("commit", "-q", "-m", message)
	return r.Git("rev-parse", "HEAD")
}

func (r *Repo) Path(rel string) string { return filepath.Join(r.Dir, rel) }
