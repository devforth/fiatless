package schemaupgrade

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// checksumManifest is the file that makes "migrations are frozen" enforceable
// instead of a comment. It sits next to the migrations so an edit to a frozen
// file and the manifest line it moves land in the same diff, in front of the
// same reviewer.
const checksumManifest = "CHECKSUMS.txt"

// TestMigrationChecksumsAreFrozen fails when a migration file's content changes
// and when a migration file exists with no manifest entry.
//
// Both directions are needed. Checking only the listed files lets a new
// migration ship unrecorded; checking only that every file is listed lets an
// applied one be edited in place, which is exactly how migrations 4, 14 and 44
// produced two different schemas under one version number.
func TestMigrationChecksumsAreFrozen(t *testing.T) {
	dir := testutil.MigrationsDir(t)
	manifestPath := filepath.Join(dir, checksumManifest)

	raw, err := os.ReadFile(manifestPath)
	if err != nil {
		t.Fatalf("read migration checksum manifest %s: %v", manifestPath, err)
	}

	recorded := make(map[string]string)
	for lineNumber, line := range strings.Split(string(raw), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// `sha256sum` output: "<hex>  <name>". Two spaces, binary marker absent.
		digest, name, ok := strings.Cut(line, "  ")
		if !ok {
			t.Fatalf("%s line %d is not sha256sum output: %q", checksumManifest, lineNumber+1, line)
		}
		name = strings.TrimSpace(name)
		if previous, exists := recorded[name]; exists {
			t.Fatalf("%s records %s twice (%s and %s)", checksumManifest, name, previous, digest)
		}
		recorded[name] = strings.TrimSpace(digest)
	}
	if len(recorded) == 0 {
		t.Fatalf("%s records no migrations; it cannot freeze anything", checksumManifest)
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read migrations dir %s: %v", dir, err)
	}
	onDisk := make(map[string]struct{})
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		onDisk[entry.Name()] = struct{}{}
	}
	if len(onDisk) == 0 {
		t.Fatalf("no migration files found in %s", dir)
	}

	for name, want := range recorded {
		if _, present := onDisk[name]; !present {
			t.Errorf("%s records %s but that file is gone; a recorded migration may not be deleted, "+
				"because a deployed database has already applied it", checksumManifest, name)
			continue
		}
		got, err := fileDigest(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("hash migration %s: %v", name, err)
		}
		if got != want {
			t.Errorf("migration %s changed after it was recorded\n"+
				"  recorded: %s\n"+
				"  on disk:  %s\n"+
				"An applied version is immutable: `migrate up` never re-runs it, so editing this file "+
				"gives an upgraded database a different schema from a fresh one under the same version "+
				"number. Add a forward migration instead, at the next free version. If this file is genuinely "+
				"unreleased, update its line in %s in the same commit.",
				name, want, got, checksumManifest)
		}
	}

	var unrecorded []string
	for name := range onDisk {
		if _, present := recorded[name]; !present {
			unrecorded = append(unrecorded, name)
		}
	}
	if len(unrecorded) > 0 {
		sort.Strings(unrecorded)
		t.Errorf("migration(s) with no checksum entry: %s\n"+
			"Record them so a later in-place edit is visible:\n"+
			"  cd application/backend/migrations && sha256sum $(ls *.sql | sort -t_ -k1 -n)",
			strings.Join(unrecorded, ", "))
	}
}

func fileDigest(path string) (string, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(body)
	return hex.EncodeToString(sum[:]), nil
}

// g0EquivalenceDocPath locates docs/G0-BASELINE-EQUIVALENCE.md relative to this
// package directory. It is not inside the migrations directory, so it cannot be
// reached through testutil.MigrationsDir -- see serialization_regex_test.go in
// internal/repositories for the established pattern of reading a repository doc
// by relative path instead of an absolute one.
const g0EquivalenceDocPath = "../../../../docs/G0-BASELINE-EQUIVALENCE.md"

// nextRepairVersionPattern locates the sentence that states the next unclaimed
// migration version.
//
// It anchors on the fragment "next repair ... at version N" rather than the
// full sentence, because that fragment is what the two documents actually have
// in common and nothing more: CHECKSUMS.txt currently reads "the NEXT repair
// starts at version 11", docs/G0-BASELINE-EQUIVALENCE.md reads "the next repair
// begins at version 10". The verb differs, the capitalisation differs, the
// clauses on either side differ -- "next repair", a verb, "at version", and a
// number do not, in either file, today. \w+ absorbs the verb, (?i) absorbs the
// capitalisation, and \s tolerates a line wrap landing between any two of these
// words the next time either file reflows.
//
// This is also the one convention CHECKSUMS.txt's own header commits both
// documents to maintaining: "State the next free number rather than a rule
// that ages ... Move it every time a version lands, in the same commit." A
// rewording that dropped the phrase "next repair ... at version" would be a
// deliberate edit sitting right next to that header, and updating this pattern
// alongside it is the same kind of deliberate edit -- not the incidental
// rewording ("starts" vs "begins") this guard already has to tolerate, and
// does.
var nextRepairVersionPattern = regexp.MustCompile(`(?i)next repair\s+\w+\s+at version\s+(\d+)`)

// claimedNextFreeMigrationVersion extracts the version number the sentence
// matching nextRepairVersionPattern states in the file at path. It fails the
// test if the file cannot be read, or if the sentence does not appear exactly
// once -- zero means this guard has nothing to check, and more than one means
// it cannot tell which is authoritative.
func claimedNextFreeMigrationVersion(t *testing.T, path string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	matches := nextRepairVersionPattern.FindAllSubmatch(raw, -1)
	if len(matches) != 1 {
		t.Fatalf("%s: expected exactly one \"next repair ... at version N\" sentence, "+
			"found %d. Restate the next free migration version using that phrase "+
			"(see nextRepairVersionPattern in checksums_test.go), or update the "+
			"pattern if the wording changed on purpose.", path, len(matches))
	}
	version, err := strconv.Atoi(string(matches[0][1]))
	if err != nil {
		t.Fatalf("%s: matched version %q is not a number: %v", path, matches[0][1], err)
	}
	return version
}

// highestOnDiskMigrationVersion returns the highest numeric prefix among the
// .sql files in dir.
func highestOnDiskMigrationVersion(t *testing.T, dir string) int {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read migrations dir %s: %v", dir, err)
	}
	highest := -1
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".sql") {
			continue
		}
		prefix, _, ok := strings.Cut(entry.Name(), "_")
		if !ok {
			continue
		}
		if version, err := strconv.Atoi(prefix); err == nil && version > highest {
			highest = version
		}
	}
	if highest < 0 {
		t.Fatalf("no numbered migration files found in %s", dir)
	}
	return highest
}

// TestNextFreeMigrationVersionMatchesDisk fails when CHECKSUMS.txt or
// docs/G0-BASELINE-EQUIVALENCE.md states a next-free migration version that
// disagrees with the migrations directory.
//
// "Frozen as a code comment is not enforceable" is the reason CHECKSUMS.txt
// exists at all (see the file header); the sentence stating the next free
// version had exactly the same problem and this is the same fix applied to
// it. An independent verifier has now caught it stale by hand twice: once
// when the stated number was already on disk, and again one migration later
// when only one of the two documents that state it was moved forward.
func TestNextFreeMigrationVersionMatchesDisk(t *testing.T) {
	dir := testutil.MigrationsDir(t)
	actualNextFree := highestOnDiskMigrationVersion(t, dir) + 1

	for _, docPath := range []string{
		filepath.Join(dir, checksumManifest),
		g0EquivalenceDocPath,
	} {
		if claimed := claimedNextFreeMigrationVersion(t, docPath); claimed != actualNextFree {
			t.Errorf("%s says the next free migration version is %d, but the highest "+
				"migration version in %s is %d, making the next free version %d. "+
				"Update the \"next repair ... at version N\" sentence in %s to say %d.",
				docPath, claimed, dir, actualNextFree-1, actualNextFree, docPath, actualNextFree)
		}
	}
}
