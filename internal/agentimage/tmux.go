package agentimage

import (
	"regexp"
	"strconv"
)

var tmuxVersion = regexp.MustCompile(`^tmux (?:next-)?(\d+)\.(\d+)`)

// TmuxAtLeast30 reports whether the output of `tmux -V` names version 3.0 or newer.
func TmuxAtLeast30(out string) bool {
	m := tmuxVersion.FindStringSubmatch(out)
	if m == nil {
		return false
	}
	major, _ := strconv.Atoi(m[1])
	return major >= 3
}
