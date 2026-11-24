// Package buildinfo names the build an operator runs: the release stamps it, a plain go build records its commit.
package buildinfo

import "runtime/debug"

// A release build sets both: -ldflags "-X fiatless/internal/buildinfo.version=<tag> -X fiatless/internal/buildinfo.commit=<sha>".
var version, commit string

// The release and the commit this binary was built from: "dev" and "unknown" when nothing recorded them.
func Get() (string, string) {
	release, revision := version, commit
	if info, ok := debug.ReadBuildInfo(); ok {
		if release == "" && info.Main.Version != "" && info.Main.Version != "(devel)" {
			release = info.Main.Version
		}
		for _, setting := range info.Settings {
			if setting.Key == "vcs.revision" && revision == "" {
				revision = setting.Value
			}
		}
	}
	if release == "" {
		release = "dev"
	}
	if revision == "" {
		revision = "unknown"
	}
	return release, revision
}
