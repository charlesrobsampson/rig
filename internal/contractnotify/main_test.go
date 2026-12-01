package contractnotify_test

import (
	"os"
	"testing"

	"github.com/charlesrobsampson/rig/internal/testkit"
)

// Fails the run when a test leaves a file or folder in the temp folder.
func TestMain(m *testing.M) { os.Exit(testkit.RunMain(m)) }
