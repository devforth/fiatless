package schemaupgrade

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// TestTheViewDefinitionProbeSeesAnInPlaceReplacement proves the probe compares
// a view's BODY rather than its name and columns.
//
// The upgrade comparison already had "relations" and "columns", and neither
// changes when a view is replaced with one that filters differently: same name,
// same output columns, different meaning. The audited stream reached for
// CREATE OR REPLACE on a view, so an in-place edit to such a file leaves an
// upgraded database running the body it last applied while a fresh install runs
// today's — and every sweep claim reading that view then selects a different set
// of rows on the two deployments. The compact baseline declares its views once,
// which is why this probe guards the shape rather than a count.
//
// The probe is exercised against a replacement made here rather than against a
// migration, because migrations 1-10 are frozen: the point is that the probe
// would see one, not that one exists.
func TestTheViewDefinitionProbeSeesAnInPlaceReplacement(t *testing.T) {
	stopPostgres := startPostgres(t)
	t.Cleanup(stopPostgres)
	db := testutil.NewPostgresDB(t)
	probe := viewDefinitionProbe(t)

	before := catalogRows(t, db, probe)
	if len(before) == 0 {
		t.Fatal("the view definition probe returned nothing on a full schema; " +
			"it would compare nothing in the upgrade test either")
	}
	// Self-referencing on purpose: CREATE OR REPLACE demands the exact same
	// column names and types, and selecting from the view itself is the only
	// body guaranteed to have them whatever the view is today. The result is
	// unqueryable, which does not matter — the probe reads the definition, and
	// this database is discarded with the test.
	if err := db.Exec(`
		CREATE OR REPLACE VIEW public.active_project_asset_holds AS
		SELECT * FROM public.active_project_asset_holds WHERE false
	`).Error; err != nil {
		t.Fatalf("replace the view in place: %v", err)
	}
	after := catalogRows(t, db, probe)
	if len(after) != len(before) {
		t.Fatalf("the replacement changed the view COUNT (%d to %d); this test is "+
			"supposed to change one body and nothing else", len(before), len(after))
	}
	if strings.Join(after, "\n") == strings.Join(before, "\n") {
		t.Fatal("a view replaced with a body that selects nothing produced the same " +
			"probe output; the probe compares names and columns, not meaning, and an " +
			"in-place view edit would pass the upgrade comparison unnoticed")
	}

	// The other half of a view's semantics, which pg_get_viewdef does not print.
	//
	// security_invoker decides whose privileges apply to the underlying tables,
	// and these views are granted to the runtime role, so it is a privilege
	// boundary; check_option decides whether writes through the view are
	// validated. Before reloptions were added to the probe row, adding
	// WITH (security_barrier = true) to a migration's CREATE VIEW in place
	// compared equal on all sixteen dimensions — an undocumented exception in a
	// clause that permits none.
	optioned := catalogRows(t, db, probe)
	if err := db.Exec(
		`ALTER VIEW public.active_project_asset_holds SET (security_barrier = true)`,
	).Error; err != nil {
		t.Fatalf("set a view option: %v", err)
	}
	withOptions := catalogRows(t, db, probe)
	if len(withOptions) != len(optioned) {
		t.Fatalf("setting a view option changed the view COUNT (%d to %d)",
			len(optioned), len(withOptions))
	}
	if strings.Join(withOptions, "\n") == strings.Join(optioned, "\n") {
		t.Fatal("ALTER VIEW ... SET (security_barrier = true) produced the same " +
			"probe output; a migration edited in place to change whose privileges " +
			"apply to the underlying tables would pass the upgrade comparison")
	}
}

func viewDefinitionProbe(t *testing.T) catalogProbe {
	t.Helper()
	for _, probe := range catalogProbes {
		if probe.name == "view definitions" {
			return probe
		}
	}
	t.Fatal("the catalog probes carry no view definition comparison")
	return catalogProbe{}
}
