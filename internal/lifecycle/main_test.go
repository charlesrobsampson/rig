package lifecycle_test

import (
	"os"
	"testing"

	"github.com/charlesrobsampson/rig/internal/testkit"
)

// Git's environment is pinned once for the process, so the tests can run in parallel
// (t.Setenv cannot be used with t.Parallel).
func TestMain(m *testing.M) {
	testkit.PinGitEnv()
	os.Exit(testkit.RunMain(m))
}
