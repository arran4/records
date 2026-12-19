// Package version provides the single canonical runtime build version for Records.
// Release builds inject Version, Commit, and Date via -ldflags.
package version

import "strings"

var (
	Version = "dev"
	Commit  = ""
	Date    = ""
)

// String returns the canonical version identifier used for display, headers, and session binding.
func String() string {
	v := strings.TrimSpace(Version)
	if v == "" {
		v = "dev"
	}
	if v == "dev" && strings.TrimSpace(Commit) != "" {
		c := strings.TrimSpace(Commit)
		if len(c) > 7 {
			c = c[:7]
		}
		return "dev+" + c
	}
	return v
}
