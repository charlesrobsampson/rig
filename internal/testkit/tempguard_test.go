package testkit

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRunGuardedPassesWhenTheRunLeavesNothing(t *testing.T) {
	code, leaked := runGuarded(func() int {
		os.RemoveAll(mustMk(t))
		return 0
	})
	if code != 0 || len(leaked) != 0 {
		t.Errorf("code = %d, leaked = %v, want 0 and nothing", code, leaked)
	}
}

func TestRunGuardedFailsAndCleansUpWhenTheRunLeavesAFolder(t *testing.T) {
	var dir string
	code, leaked := runGuarded(func() int { dir = mustMk(t); return 0 })
	if code == 0 || len(leaked) != 1 || leaked[0] != filepath.Base(dir) {
		t.Errorf("code = %d, leaked = %v, want non-zero and %s", code, leaked, filepath.Base(dir))
	}
	if _, err := os.Stat(dir); err == nil {
		t.Error("the leaked folder was not removed")
	}
}

func TestRunGuardedKeepsAFailingCode(t *testing.T) {
	if code, _ := runGuarded(func() int { return 3 }); code != 3 {
		t.Errorf("code = %d, want 3", code)
	}
}

func TestRunGuardedCleansUpAndRestoresTmpdirOnPanic(t *testing.T) {
	before := os.Getenv("TMPDIR")
	var dir string
	func() {
		defer func() { recover() }()
		runGuarded(func() int { dir = os.Getenv("TMPDIR"); mustMk(t); panic("boom") })
	}()
	if _, err := os.Stat(dir); err == nil {
		t.Error("the private folder survived a panic")
	}
	if os.Getenv("TMPDIR") != before {
		t.Error("TMPDIR was not restored")
	}
}

// The helpers other tests rely on leave nothing behind once their test is over.
func TestHelpersLeaveNothingAfterTheirTest(t *testing.T) {
	PinGitEnv()
	code, leaked := runGuarded(func() int {
		t.Run("sub", func(t *testing.T) {
			NewRepo(t).WriteFile("a/b.txt", "x")
			RealTempDir(t)
			t.TempDir()
		})
		return 0
	})
	if code != 0 || len(leaked) != 0 {
		t.Errorf("code = %d, leaked = %v", code, leaked)
	}
}

func mustMk(t *testing.T) string {
	t.Helper()
	d, err := os.MkdirTemp("", "leak")
	if err != nil {
		t.Fatal(err)
	}
	return d
}
