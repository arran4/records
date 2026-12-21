// Package version receives runtime metadata from the generated CLI entry point.
package version

import (
	"runtime/debug"
	"strings"
)

var (
	running       = "dev"
	runningCommit = "none"
	runningDate   = "unknown"
)

// Initialize is called once by generated main, using its canonical linker values.
// It also supplies a useful fallback for source builds with Go build metadata.
func Initialize(version, commit, date string) (string, string, string) {
	if version == "dev" {
		dirty := false
		if info, ok := debug.ReadBuildInfo(); ok {
			if info.Main.Version != "" && info.Main.Version != "(devel)" {
				version = info.Main.Version
			}
			for _, setting := range info.Settings {
				switch setting.Key {
				case "vcs.revision":
					if commit == "none" {
						commit = setting.Value
					}
				case "vcs.time":
					if date == "unknown" {
						date = setting.Value
					}
				case "vcs.modified":
					dirty = setting.Value == "true"
				}
			}
		}
		if version == "dev" && commit != "none" && strings.TrimSpace(commit) != "" {
			version += "+" + commit[:min(len(commit), 7)]
			if dirty {
				version += ".dirty"
			}
		}
	}
	running = version
	runningCommit = commit
	runningDate = date
	return version, commit, date
}

// String reports the same runtime version as the generated CLI.
func String() string { return running }

// Commit reports the same runtime commit as the generated CLI.
func Commit() string { return runningCommit }

// Date reports the same runtime build date as the generated CLI.
func Date() string { return runningDate }
