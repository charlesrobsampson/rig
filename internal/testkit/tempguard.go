package testkit

import (
	"fmt"
	"os"
	"sort"
	"testing"
)

// RunMain runs a package's tests with a private temp folder and fails the run when the
// tests leave anything in it. Use it as the body of TestMain:
//
//	func TestMain(m *testing.M) { os.Exit(testkit.RunMain(m)) }
//
// Whatever is left is named on stderr and removed, so the machine's temp folder stays
// clean even when a test leaks.
func RunMain(m *testing.M) int {
	code, leaked := runGuarded(m.Run)
	if len(leaked) > 0 {
		fmt.Fprintf(os.Stderr, "FAIL: the tests left %d entries in the temp folder: %v\n", len(leaked), leaked)
	}
	return code
}

// runGuarded points TMPDIR at a new folder for the duration of run. It returns run's exit
// code (1 if run passed but left entries behind) and the names of the entries left. The
// folder is removed and TMPDIR restored on every exit, a panic included.
func runGuarded(run func() int) (code int, leaked []string) {
	dir, err := os.MkdirTemp("", "rt")
	if err != nil {
		fmt.Fprintln(os.Stderr, "testkit: cannot make a private temp folder:", err)
		return 1, nil
	}
	old, had := os.LookupEnv("TMPDIR")
	os.Setenv("TMPDIR", dir)
	defer func() {
		if had {
			os.Setenv("TMPDIR", old)
		} else {
			os.Unsetenv("TMPDIR")
		}
		os.RemoveAll(dir)
	}()
	code = run()
	if entries, err := os.ReadDir(dir); err == nil {
		for _, e := range entries {
			leaked = append(leaked, e.Name())
		}
		sort.Strings(leaked)
	}
	if len(leaked) > 0 && code == 0 {
		code = 1
	}
	return code, leaked
}
