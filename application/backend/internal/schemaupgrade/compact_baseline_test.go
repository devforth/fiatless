package schemaupgrade

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"gorm.io/gorm"

	"fiatless/internal/testutil"
)

// auditedBaselineCommit is the audited pre-squash stream: 81 versions, 162 files,
// head 112. Tag legacy-migration-baseline-v0 points at it.
//
// G0 replaced that stream with an eight-version baseline. The schema it produces has
// to be the audited one, and the only honest source for the audited one is the
// commit that still contains it — replaying today's files proves nothing, because
// today's files ARE the compact stream.
const auditedBaselineCommit = "a86cc93"

// auditedBaselineThroughVersion is the audited head. Everything is replayed; there
// is no "and then today's migrations on top", because the compact baseline is not an
// upgrade of the audited stream but a replacement for it.
const auditedBaselineThroughVersion = 112

// compactBaselineThroughVersion is the last version of the frozen baseline, and it
// is the reason this test compares migrations 1-8 rather than the whole directory.
//
// The equivalence claim is about the BASELINE: migrations/CHECKSUMS.txt states it
// as "the baseline is FROZEN as of v1 ... so the NEXT repair starts at version 11".
// Quoted exactly, because this comment said "every later repair starts at" and
// that is the phrasing CHECKSUMS.txt itself records as a past collision: a rule
// of that form ages into an instruction to reuse a number already on disk. State
// the next free one. A
// version-9-and-above migration is forward schema evolution, so it MUST change the
// schema away from the audited one -- that is what a repair is. Comparing the full
// directory therefore reports every post-baseline migration as a divergence: at the
// time this fixture was unskipped, migration 9 alone contributed four such rows
// (a column, its ordinal, its comment and its CHECK on deposit_wallets).
//
// Absorbing those into declaredBaselineDifferences was the other option and it is
// the wrong one twice over: it would grow an allowlist entry per migration forever,
// and each entry is a row DROPPED from the comparison, so the fixture would decay
// into decoration exactly as it accumulated the migrations it is meant to survive.
// Pinning the compact side to the frozen range instead needs no maintenance at all
// -- versions 10, 11 and 12 change nothing here -- while an edit to any of files
// 1-8 still fails, which is the property G0 item 9 asks for.
const compactBaselineThroughVersion = 8

// TestCompactBaselineMatchesTheAuditedStream is the fixture G0 step 9 asks for, and
// it replaces the per-migration round-trip tests rather than merely outliving them.
//
// Those tests each proved one historical version applied and rolled back. Squashing
// the stream removes the versions they name, so they cannot survive — but the
// guarantee they collectively provided must, and it is this: the schema a fresh
// install of the FROZEN BASELINE gets is exactly the schema the audited stream
// produced. Asserting that once, against the audited commit, is stronger than
// asserting it 54 times against intermediate states that no deployment will ever
// occupy again.
//
// "Frozen baseline" rather than "the migrations directory" is load-bearing and is
// argued at compactBaselineThroughVersion: repairs at version 9 and above are
// SUPPOSED to change the schema, so including them would make this fail by
// construction on every future migration.
//
// Kept through v1 acceptance, per the plan. It is the only thing standing between
// the compact baseline and a silent divergence from the schema this system was
// audited against.
func TestCompactBaselineMatchesTheAuditedStream(t *testing.T) {
	if testing.Short() {
		t.Skip("builds two full schemas in a container")
	}

	// Registered before any database is created so it runs last: t.Cleanup is LIFO
	// and the per-database drops must happen while the container is alive.
	stopPostgres := startPostgres(t)
	t.Cleanup(stopPostgres)

	// A fresh install of the frozen baseline, built the same way testutil builds
	// its template — every up-migration exec'd in version order as the schema
	// owner — but stopped at the last frozen version. See
	// compactBaselineThroughVersion for why it stops there.
	compact := testutil.NewEmptyPostgresDB(t)
	applyCompactBaselineMigrations(t, compact)

	audited := testutil.NewEmptyPostgresDB(t)
	applyAuditedBaselineMigrations(t, audited)
	assertAuditedShapeIsTheAuditedOne(t, audited, compact)

	for _, probe := range catalogProbes {
		auditedRows := catalogRows(t, audited, probe)
		compactRows := catalogRows(t, compact, probe)
		if len(compactRows) == 0 {
			// A probe returning nothing on both databases compares nothing, which
			// is how a comparison degrades into decoration without failing.
			t.Errorf("catalog probe %q returned no rows on the compact baseline; "+
				"it proves nothing", probe.name)
			continue
		}
		auditedRows = canonicaliseArrayCasts(
			withoutDeclaredBaselineDifferences(auditedRows))
		compactRows = canonicaliseArrayCasts(
			withoutDeclaredBaselineDifferences(compactRows))
		reportDifference(t, probe.name, auditedRows, compactRows)
	}
}

// declaredBaselineDifferences are the ONLY differences G0 accepts, each with the
// reason it is accepted. Everything else the probes report is a real divergence.
//
// They are matched as substrings against catalog rows rather than filtered by a
// blanket rule, so a difference that merely resembles one of these still fails.
var declaredBaselineDifferences = []string{
	// The one obsolete table G0 removed: no model, no caller, and no reference of
	// any kind outside the migrations that created it. Its absence is the point of
	// removing it, so it cannot also be a failure.
	"blockchain_parse_errors",

	// The default project's provenance marker names its creating migration. Its only
	// consumer is that migration's own rollback, which uses it to delete just its
	// own row, so a marker naming the removed `6_external_api_foundation` — the
	// audited stream's file, not the `6_` in this directory — would make that
	// guarantee unmatchable. Nothing in the application reads it.
	"migration:6_external_api_foundation",
	"migration:8_functions_triggers_views_constraints_grants",
}

// wholeArrayCast matches the "cast the whole array" decoration in BOTH the
// spellings the catalog emits, and consumes the wrapping parens only together
// with the cast that required them.
//
// That last clause is the entire bug the previous rule had. It opened with an
// unconditional `\(?`, so it ate the `(` of `ANY (ARRAY[...])` whenever no cast
// followed — and never put it back, because the replacement always re-emitted a
// bare `ARRAY[...]`. One side then read `ANY (ARRAY[...])` and the other
// `ANY ARRAY[...])`, an unbalanced paren that is not a schema difference at all.
// Here the leading `(` can only be consumed by the first alternative, which also
// requires the `)::text[]` that closes it.
var wholeArrayCast = regexp.MustCompile(
	`\((ARRAY\[[^]]*\])\)::text\[\]|(ARRAY\[[^]]*\])::text\[\]`)

// arrayLiteralPattern matches a bare ARRAY[...] literal. It touches no
// surrounding punctuation.
var arrayLiteralPattern = regexp.MustCompile(`ARRAY\[([^]]*)\]`)

// elementTextCast strips the per-element ::text decoration in either spelling.
var elementTextCast = regexp.MustCompile(`^\((.*)\)::text$|^(.*)::text$`)

// canonicaliseArrayCasts reduces every spelling of a text IN-list to one form.
//
// This is the only textual normalisation the comparison performs, and it exists
// because it is unavoidable rather than convenient. The compact baseline defines the
// schema from pg_dump's rendering of it, and PostgreSQL re-normalises
// `ANY ((ARRAY['a'::varchar, ...])::text[])` into a per-element cast when that
// rendering is parsed back in. Same predicate, different spelling.
//
// FOUR spellings have to collapse, and the divide is TWO-dimensional -- which
// stream built the schema, crossed with which catalog renderer prints it. Measured
// on the two live databases rather than reasoned about:
//
//	                        audited stream                 compact baseline
//	pg_get_constraintdef   (ARRAY['a'::varchar])::text[]   ARRAY[('a'::varchar)::text]
//	pg_get_indexdef        (ARRAY['a'::varchar])::text[]   ARRAY[('a'::varchar)::text]
//	pg_get_viewdef          ARRAY['a'::varchar]::text[]    ARRAY['a'::varchar::text]
//
// So one rule serves all three renderers after all: erase the whole-array cast
// (both spellings), then erase the per-element cast (both spellings). What defeated
// the three earlier attempts was not the renderers disagreeing but the paren bug
// described on wholeArrayCast, which showed up as 212 constraint and 24 index rows
// differing by a single unbalanced bracket.
//
// It is renderer-erasing and not content-erasing, which is what makes it legitimate
// on both sides of the same probe: it removes a ::text[] or ::text cast decoration
// from inside an ARRAY[...] literal, and normalises whitespace at the element
// boundaries it splits on -- and nothing else. So two sides whose element LISTS
// differ -- in value, in count, or in order -- still differ afterwards, and a cast
// to any type other than text is left in place to differ on.
//
// Stated as the invariant a reviewer fuzzed it against: with strip(s) deleting
// every ::text[], ::text, space and paren, strip(canonicaliseArrayCasts(s)) ==
// strip(s) held over 400,000 adversarial rows. The collapse classes are a SUBSET
// of "identical modulo cast, paren and whitespace decoration", so a difference in
// element value, count or order survives strip and therefore survives this.
//
// The [^]]* element scan stops at the first ']', so a literal containing a bracket
// would be matched short and normalised LESS, never more -- the failure mode is a
// spurious FAIL that announces itself, not a silently swallowed difference. Both
// inputs are frozen (audited at a86cc93, compact at checksummed files 1-8), and a
// scan of all 10,192 array literals across the two streams found no nested and no
// bracket-bearing one.
func canonicaliseArrayCasts(rows []string) []string {
	canonical := make([]string, 0, len(rows))
	for _, row := range rows {
		// Exactly one alternative matches, so $1$2 is the surviving literal.
		row = wholeArrayCast.ReplaceAllString(row, "$1$2")
		canonical = append(canonical, arrayLiteralPattern.ReplaceAllStringFunc(row,
			func(match string) string {
				inner := arrayLiteralPattern.FindStringSubmatch(match)[1]
				parts := strings.Split(inner, ", ")
				for index, part := range parts {
					part = strings.TrimSpace(part)
					if groups := elementTextCast.FindStringSubmatch(part); groups != nil {
						if groups[1] != "" {
							part = groups[1]
						} else {
							part = groups[2]
						}
					}
					parts[index] = part
				}
				return "ARRAY[" + strings.Join(parts, ", ") + "]"
			}))
	}
	return canonical
}

func withoutDeclaredBaselineDifferences(rows []string) []string {
	kept := make([]string, 0, len(rows))
	for _, row := range rows {
		declared := false
		for _, difference := range declaredBaselineDifferences {
			if strings.Contains(row, difference) {
				declared = true
				break
			}
		}
		if !declared {
			kept = append(kept, row)
		}
	}
	return kept
}

// assertAuditedShapeIsTheAuditedOne fails if the replay did not actually produce the
// audited schema.
//
// Without it the whole test degrades silently into comparing the compact baseline
// against itself the moment the pin stops resolving to what we think it does — a
// comparison that reports no differences because it is measuring one database twice.
//
// The chosen witness is the table G0 deliberately removed: it must exist in the
// audited replay and must NOT exist in the compact baseline. One fact proves both
// that the replay is the old stream and that the removal really happened.
func assertAuditedShapeIsTheAuditedOne(t *testing.T, audited, compact *gorm.DB) {
	t.Helper()

	var auditedHas bool
	if err := audited.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			 WHERE n.nspname = 'public' AND c.relname = 'blockchain_parse_errors'
		)`).Row().Scan(&auditedHas); err != nil {
		t.Fatalf("probe the audited replay for the removed table: %v", err)
	}
	if !auditedHas {
		t.Fatalf("the audited replay of %s has no blockchain_parse_errors table; the "+
			"pin no longer resolves to the audited stream, so this test would be "+
			"comparing the compact baseline against itself",
			auditedBaselineCommit)
	}

	var compactHas bool
	if err := compact.Raw(`
		SELECT EXISTS (
			SELECT 1 FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
			 WHERE n.nspname = 'public' AND c.relname = 'blockchain_parse_errors'
		)`).Row().Scan(&compactHas); err != nil {
		t.Fatalf("probe the compact baseline for the removed table: %v", err)
	}
	if compactHas {
		t.Fatal("the compact baseline still creates blockchain_parse_errors; the " +
			"removal G0 recorded did not happen")
	}
}

// applyCompactBaselineMigrations applies today's up-migrations up to and including
// compactBaselineThroughVersion, in version order, straight from the migrations
// directory.
//
// It deliberately does not use testutil.NewPostgresDB: that clones a template built
// from the WHOLE directory, which is the right thing for every other test and the
// wrong thing here.
func applyCompactBaselineMigrations(t *testing.T, db *gorm.DB) {
	t.Helper()

	dir := testutil.MigrationsDir(t)
	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("read migrations dir %s: %v", dir, err)
	}

	var names []string
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".up.sql") {
			continue
		}
		version, err := migrationVersion(entry.Name())
		if err != nil {
			t.Fatal(err)
		}
		if version <= compactBaselineThroughVersion {
			names = append(names, entry.Name())
		}
	}
	// A silently empty replay would compare an EMPTY database against the audited
	// one and report every audited object as a difference, which reads as a
	// catastrophic divergence rather than as a broken fixture.
	// len(names) == 0 is checked separately because the count test alone is
	// satisfied by 0 == 0, which is the one mis-set value that would sail past a
	// guard whose whole purpose is to stop an empty replay.
	if len(names) == 0 || len(names) != compactBaselineThroughVersion {
		t.Fatalf("expected %d frozen baseline up-migrations in %s, found %d: the "+
			"baseline range is not what compactBaselineThroughVersion claims",
			compactBaselineThroughVersion, dir, len(names))
	}
	sortByVersion(t, names)

	for _, name := range names {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("read migration %s: %v", name, err)
		}
		if err := db.Exec(string(body)).Error; err != nil {
			t.Fatalf("apply compact baseline migration %s: %v", name, err)
		}
	}
	t.Logf("applied %d frozen baseline migrations from %s", len(names), dir)
}

// applyAuditedBaselineMigrations replays every up-migration the audited commit had,
// in version order, straight from git.
func applyAuditedBaselineMigrations(t *testing.T, db *gorm.DB) {
	t.Helper()

	// git runs in the PACKAGE directory, not in the migrations directory. The
	// migrations directory is overridable (FIATLESS_MIGRATIONS_DIR), and when it
	// points outside the checkout git fails with "not a git repository" — a message
	// that says nothing about the pin. The package directory is always inside the
	// repository because it is where this file lives.
	//
	// --full-tree makes the pathspec repo-root-relative. Without it git resolves it
	// against the working directory and the listing comes back empty, which would
	// surface as "the pin is wrong" rather than as a bad pathspec.
	listing := git(t, ".", "ls-tree", "--full-tree", "--name-only",
		auditedBaselineCommit, pinnedMigrationPrefix)

	var names []string
	for _, line := range strings.Split(strings.TrimSpace(listing), "\n") {
		base := path.Base(strings.TrimSpace(line))
		if !strings.HasSuffix(base, ".up.sql") {
			continue
		}
		version, err := migrationVersion(base)
		if err != nil {
			t.Fatal(err)
		}
		if version <= auditedBaselineThroughVersion {
			names = append(names, base)
		}
	}
	if len(names) == 0 {
		t.Fatalf("commit %s has no up-migrations under %s; the pin is wrong or the "+
			"history was rewritten", auditedBaselineCommit, pinnedMigrationPrefix)
	}
	sortByVersion(t, names)

	for _, name := range names {
		body := git(t, ".", "show", auditedBaselineCommit+":"+pinnedMigrationPrefix+name)
		if err := db.Exec(body).Error; err != nil {
			t.Fatalf("apply audited migration %s: %v", name, err)
		}
	}
	t.Logf("replayed %d audited migrations from %s", len(names), auditedBaselineCommit)
}
