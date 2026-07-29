package schemaupgrade

import "testing"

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
