package schemaupgrade

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// requiredCatalogProbes is the set of comparison dimensions the fresh-versus-
// upgraded equivalence argument depends on. Each line says what a deployment
// loses if that dimension stops being compared.
//
// This list exists because deleting a probe is invisible. Both equivalence
// tests iterate catalogProbes, so removing an entry makes them compare less and
// still pass — and the one that DOES guard vacuity only catches a probe that
// returns no rows, never a probe that is no longer there. Pinning the set makes
// dropping a dimension an act that has to edit this file and say why.
//
// Adding a probe is deliberately allowed: more comparison is never the failure
// mode. Only absence is.
var requiredCatalogProbes = map[string]string{
	"relations": "a table, view or sequence present in one schema and absent " +
		"in the other is the coarsest possible divergence",
	"columns": "type, nullability and default drift silently changes what the " +
		"application can store",
	"column order": "position matters to INSERT without a column list and to " +
		"anything reading by index",
	"view definitions": "relations and columns cannot see a view's BODY, so a " +
		"view rewritten by CREATE OR REPLACE compares equal without this",
	"constraints": "the CHECKs and uniqueness this project deliberately puts " +
		"in the database instead of in Go — losing one moves a money invariant " +
		"out of PostgreSQL without anybody deciding to",
	"foreign key match and actions": "MATCH SIMPLE and ON DELETE are defaults " +
		"that never appear in the migration that relies on them",
	"indexes": "a missing unique index is a missing uniqueness guarantee, not " +
		"a performance regression",
	"triggers": "immutability and fencing on this project are enforced by " +
		"triggers; an absent trigger is an absent guard",
	"functions": "trigger bodies and plpgsql helpers live here, and CREATE OR " +
		"REPLACE hides which definition is live",
	"relation grants": "a table the runtime role cannot read fails at runtime, not at migration time",
	"column grants":   "a single missing column grant has already been shipped once on this project",
	"function grants": "an ungranted function is a trigger that cannot fire for the runtime role",
	"schema grants":   "usage on the schema gates every object inside it",
	"default privileges": "objects created LATER inherit these, so drift here " +
		"is a future outage rather than a present one",
	"comments":    "operator-facing documentation of why a constraint exists",
	"seeded rows": "reference data the application treats as present",
}

// TestEveryRequiredCatalogProbeIsStillPresent pins the probe SET (R2).
//
// The equivalence tests are only as strong as the dimensions they compare, and
// nothing stopped that list from shrinking. This does not check the queries —
// the historical-upgrade test already fails a probe that returns no rows on a
// fresh install — it checks that each dimension is still being asked about at
// all.
func TestEveryRequiredCatalogProbeIsStillPresent(t *testing.T) {
	present := make(map[string]int, len(catalogProbes))
	for _, probe := range catalogProbes {
		present[probe.name]++
	}

	for name, why := range requiredCatalogProbes {
		switch present[name] {
		case 1:
		case 0:
			t.Errorf("catalog probe %q is gone. The fresh-versus-upgraded "+
				"comparison no longer covers it, and it matters because %s", name, why)
		default:
			t.Errorf("catalog probe %q appears %d times; a duplicated dimension "+
				"makes a difference report ambiguous about which query found it",
				name, present[name])
		}
	}

	// An empty probe list would satisfy a "for range" over nothing, so the count
	// is asserted independently of the loop above.
	if len(catalogProbes) < len(requiredCatalogProbes) {
		t.Fatalf("catalogProbes has %d entries, fewer than the %d required "+
			"dimensions", len(catalogProbes), len(requiredCatalogProbes))
	}
	for _, probe := range catalogProbes {
		if probe.query == "" {
			t.Errorf("catalog probe %q has an empty query, so it compares nothing "+
				"while still appearing in the set", probe.name)
		}
	}
}

// TestTheSeededRowsProbeCarriesSignal closes the vacuity mode the probe-set pin
// does not reach, and which an independent verifier located precisely (R2).
//
// The "seeded rows" probe is the file's own "Accounting invariant". Its second
// half is a UNION ALL of six count(*) rows — chain_assets, chain_asset_states,
// project_chain_transaction_roles, blockchains, chains, coins — and NO migration
// inserts into any of them on a fresh install, so all six are 0 = 0. The
// existing "returned no rows" guard cannot see that: a count(*) subquery always
// returns a row.
//
// So a probe can be entirely vacuous while returning rows, which is the third
// vacuity mode — not deletion, not emptiness, but MEANINGLESSNESS. My earlier
// claim that "only a deleted probe was invisible" was wrong for exactly this
// case.
//
// The signal this probe does carry is its one real row, the seeded default
// project. If migration seeding of projects ever disappeared, or the probe were
// reduced to its counts, every row would be a zero count and the comparison
// would be 0 = 0 seven times while still passing every other guard in the
// package.
func TestTheSeededRowsProbeCarriesSignal(t *testing.T) {
	if testing.Short() {
		t.Skip("builds a full schema in a container")
	}
	stopPostgres := startPostgres(t)
	t.Cleanup(stopPostgres)

	var seeded *catalogProbe
	for i := range catalogProbes {
		if catalogProbes[i].name == "seeded rows" {
			seeded = &catalogProbes[i]
		}
	}
	if seeded == nil {
		t.Fatal("the \"seeded rows\" probe is gone; see requiredCatalogProbes")
	}

	rows := catalogRows(t, testutil.NewPostgresDB(t), *seeded)
	if len(rows) == 0 {
		t.Fatal("the seeded-rows probe returned nothing at all")
	}
	var carrying []string
	for _, row := range rows {
		// A zero count carries no signal: both databases are built the same way,
		// so 0 = 0 always agrees.
		if strings.HasPrefix(row, "SEEDCOUNT|") && strings.HasSuffix(row, "|0") {
			continue
		}
		carrying = append(carrying, row)
	}
	if len(carrying) == 0 {
		t.Fatalf("every one of the %d rows the seeded-rows probe returned is a zero "+
			"count, so the accounting-invariant comparison is 0 = 0 and agrees "+
			"whatever the two migration streams did: %v", len(rows), rows)
	}
}
