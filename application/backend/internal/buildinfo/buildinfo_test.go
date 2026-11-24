package buildinfo

import "testing"

// What a release stamps wins over what the toolchain recorded; nothing recorded still names the build as such.
func TestTheStampedReleaseAndCommitNameTheBuild(t *testing.T) {
	stamped := func(release, revision string) (string, string) {
		previousVersion, previousCommit := version, commit
		version, commit = release, revision
		defer func() { version, commit = previousVersion, previousCommit }()
		return Get()
	}
	if release, revision := stamped("v1.2.3", "0123abc"); release != "v1.2.3" || revision != "0123abc" {
		t.Fatalf("stamped build = %s %s, want v1.2.3 0123abc", release, revision)
	}
	// A test binary records no release and no VCS state.
	if release, revision := stamped("", ""); release != "dev" || revision != "unknown" {
		t.Fatalf("unstamped build = %s %s, want dev unknown", release, revision)
	}
}
