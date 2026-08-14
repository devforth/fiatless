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
// applied one be edited in place, which is exactly how pre-v1 migrations 4, 14
// and 44 produced two different schemas under one version number.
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
// begins at version 11". The verb differs, the capitalisation differs, the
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

// totalVersionsClaimPattern locates the sentence in CHECKSUMS.txt that states
// how many migration versions currently live in this directory ("... in
// whichever of the N versions owns that object"). Same anchoring strategy as
// nextRepairVersionPattern: a short, distinctive fragment that tolerates
// wording drift around the number without tolerating drift IN it.
var totalVersionsClaimPattern = regexp.MustCompile(`(?i)whichever of the\s+(\d+)\s+versions`)

// ruleNextVersionPattern locates THE RULE's own restatement of the next free
// migration version ("... forward migration at version N or above"). It
// states the same fact nextRepairVersionPattern guards, in a second sentence
// -- which is exactly why the two went stale independently before: version 11
// landed, one sentence was moved, the other was not, and nothing caught it
// because nothing read this one.
var ruleNextVersionPattern = regexp.MustCompile(`(?i)forward migration at version\s+(\d+)\s+or above`)

// definitionOfDoneDocPath locates docs/V1-DEFINITION-OF-DONE.md relative to
// this package directory. Same relative-path idiom as g0EquivalenceDocPath.
const definitionOfDoneDocPath = "../../../../docs/V1-DEFINITION-OF-DONE.md"

// manifestGateCountPattern locates the automated-gate row that states how many
// migration versions, .sql files and checksum entries this directory holds:
// "N versions, M up/down SQL files, M matching checksums".
//
// This is a COUNT claim, and it is a different phrasing class from everything
// guarded above. The two patterns above read a sentence naming the next free
// NUMBER; a count sentence states the same disk facts in a shape neither of
// them can see, and nothing read this class at all. What that cost is on the
// record: an independent verifier found this row stating all three numbers one
// short -- while both next-free-number guards passed, and while a prose line
// in the row's own document stated the counts correctly, so the file
// contradicted itself in public.
//
// Anchored on the three numbers and the words between them, not on the row: the
// table cell around it is prose that gets rewritten, the claim is not.
var manifestGateCountPattern = regexp.MustCompile(
	`(?i)(\d+)\s+versions,\s+(\d+)\s+up/down SQL files,\s+(\d+)\s+matching checksums`)

// TestManifestGateCountClaimMatchesDisk fails when that row's counts disagree
// with the migrations directory.
//
// The row is a live claim, not a dated record: its own table preamble scopes
// the rows marked "reverified" as rerun "at current HEAD". So it is a fact that
// drifts on every new migration, checked nowhere -- the exact combination
// TestChecksumsSecondaryVersionClaimsMatchDisk exists for, in the one phrasing
// that guard cannot read.
//
// Two disk facts settle three numbers. TestMigrationChecksumsAreFrozen already
// pins the manifest to the .sql files in both directions -- every file
// recorded, every record a file -- so the checksum count IS the file count, and
// comparing the document's third number against the same disk count is not a
// weaker check than parsing the manifest again here.
func TestManifestGateCountClaimMatchesDisk(t *testing.T) {
	dir := testutil.MigrationsDir(t)
	versionsOnDisk := highestOnDiskMigrationVersion(t, dir)

	sqlFiles, err := filepath.Glob(filepath.Join(dir, "*.sql"))
	if err != nil {
		t.Fatalf("glob migrations in %s: %v", dir, err)
	}
	filesOnDisk := len(sqlFiles)
	if filesOnDisk == 0 {
		t.Fatalf("no migration files found in %s; this guard would pass vacuously", dir)
	}

	raw, err := os.ReadFile(definitionOfDoneDocPath)
	if err != nil {
		t.Fatalf("read %s: %v", definitionOfDoneDocPath, err)
	}
	matches := manifestGateCountPattern.FindAllSubmatch(raw, -1)
	if len(matches) != 1 {
		t.Fatalf("%s: expected exactly one \"N versions, M up/down SQL files, M matching "+
			"checksums\" claim, found %d. Restate it using that phrase, or update "+
			"manifestGateCountPattern in checksums_test.go if the wording changed on purpose.",
			definitionOfDoneDocPath, len(matches))
	}

	// Unlike the migration-number pins, the fix for a failure here is to correct
	// the DOCUMENT: these are counts of what is on disk, and disk is authoritative.
	for _, claim := range []struct {
		label string
		got   []byte
		want  int
	}{
		{"versions", matches[0][1], versionsOnDisk},
		{"up/down SQL files", matches[0][2], filesOnDisk},
		{"matching checksums", matches[0][3], filesOnDisk},
	} {
		claimed, convErr := strconv.Atoi(string(claim.got))
		if convErr != nil {
			t.Fatalf("%s: %s count %q is not a number: %v",
				definitionOfDoneDocPath, claim.label, claim.got, convErr)
		}
		if claimed != claim.want {
			t.Errorf("%s claims %d %s, but %s holds %d. Correct the document: the "+
				"directory is authoritative for its own contents.",
				definitionOfDoneDocPath, claimed, claim.label, dir, claim.want)
		}
	}
}

// extractVersionClaim finds pattern in the file at path and returns the
// single captured number. label names the sentence for failure messages
// only. It fails the test if the file cannot be read, or if the pattern does
// not match exactly once -- zero means this guard has nothing to check
// (usually because the sentence was reworded out from under it, which needs
// a human to update the pattern alongside the wording), and more than one
// means it cannot tell which occurrence is authoritative.
func extractVersionClaim(t *testing.T, path string, pattern *regexp.Regexp, label string) int {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	matches := pattern.FindAllSubmatch(raw, -1)
	if len(matches) != 1 {
		t.Fatalf("%s: expected exactly one %s sentence, found %d. Restate it "+
			"using that phrase (see %s in checksums_test.go), or update the "+
			"pattern if the wording changed on purpose.", path, label, len(matches), pattern.String())
	}
	version, err := strconv.Atoi(string(matches[0][1]))
	if err != nil {
		t.Fatalf("%s: matched %s value %q is not a number: %v", path, label, matches[0][1], err)
	}
	return version
}

// claimedNextFreeMigrationVersion extracts the version number the sentence
// matching nextRepairVersionPattern states in the file at path.
func claimedNextFreeMigrationVersion(t *testing.T, path string) int {
	t.Helper()
	return extractVersionClaim(t, path, nextRepairVersionPattern, `"next repair ... at version N"`)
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

// TestChecksumsSecondaryVersionClaimsMatchDisk fails when CHECKSUMS.txt's other
// two version claims disagree with the migrations directory: the total
// version count ("... in whichever of the N versions owns that object") and
// THE RULE's own restatement of the next free version ("... forward migration
// at version N or above").
//
// TestNextFreeMigrationVersionMatchesDisk already guards one sentence stating
// a next-free-version fact; that alone was not enough. An independent
// verifier found CHECKSUMS.txt self-contradicting while that guard was
// passing: "whichever of the nine versions" with ten already on disk, and
// separately "add a new forward migration at version 9 or above" with 9 and
// 10 already taken -- the exact stale-lower-bound defect the file's own
// header warns about, three lines below where it warns about it, uncaught
// because neither sentence is the one the existing guard reads.
//
// Both patterns are scoped to CHECKSUMS.txt only, unlike
// TestNextFreeMigrationVersionMatchesDisk's loop over two files: neither
// phrase is duplicated into docs/G0-BASELINE-EQUIVALENCE.md today, and
// looping over a file with nothing to match would trip extractVersionClaim's
// "found 0" failure -- correct behaviour for a sentence that went missing,
// wrong here, where the sentence was simply never written into that file in
// the first place.
//
// Why these two and not every number in the file: both restate a fact that is
// ALREADY computed elsewhere in this test file (highestOnDiskMigrationVersion
// and its +1) and that changes on every new migration, which is exactly the
// combination that goes stale silently -- a fact that drifts, checked nowhere.
// The header's "TEN VERSIONS ... EIGHT OF BASELINE, PLUS TWO REPAIRS" is
// deliberately left unguarded: eight of those is compactBaselineThroughVersion,
// a frozen architectural constant that cannot drift on its own, and pattern-matching
// English number words ("nine" vs "ten" vs "eleven") to police the other half
// would add a words-to-int table for a claim that already reads as decoration
// rather than a fact a reader relies on -- the kind of guard that fires on
// innocent rewording and moves the problem rather than closing it.
func TestChecksumsSecondaryVersionClaimsMatchDisk(t *testing.T) {
	dir := testutil.MigrationsDir(t)
	manifestPath := filepath.Join(dir, checksumManifest)
	highest := highestOnDiskMigrationVersion(t, dir)

	if claimed := extractVersionClaim(t, manifestPath, totalVersionsClaimPattern,
		`"whichever of the N versions"`); claimed != highest {
		t.Errorf("%s says the rule is in whichever of the %d versions, but %s "+
			"has %d numbered migrations today. Update the \"whichever of the N "+
			"versions\" sentence to say %d.", manifestPath, claimed, dir, highest, highest)
	}

	if claimed := extractVersionClaim(t, manifestPath, ruleNextVersionPattern,
		`"forward migration at version N or above"`); claimed != highest+1 {
		t.Errorf("%s's RULE says add a new forward migration at version %d or "+
			"above, but the highest migration version in %s is %d, making the "+
			"next free version %d. Update the \"forward migration at version N "+
			"or above\" sentence to say %d.",
			manifestPath, claimed, dir, highest, highest+1, highest+1)
	}
}
