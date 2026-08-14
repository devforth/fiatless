package repositories_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

// knownRedundantIndexes are the cases that CANNOT be fixed.
//
// Count-free on purpose. This read "the two cases ... Both live in ... Two
// duplicate indexes" for as long as the map below held ONE entry: the sentence
// was true when there were two, and nothing failed when the migration named
// below dropped the other. A comment that counts a list it sits above is stale
// from the first edit to the list.
//
// Each lives in migration 1, which is published in devforth/fiatless:latest and
// has been applied by databases in the wild. golang-migrate stores no checksum,
// so an already-migrated database never re-runs migration 1 — editing it would
// give new deployments a different schema from existing ones with nothing to
// detect the divergence. A duplicate index costs far less than that.
var knownRedundantIndexes = map[string]string{
	"idx_blockchains_chain_id": "migration 1 is published; editing it would diverge new deployments from existing ones",
	// idx_wallets_meta_blockchain_main_wallet was here until migration 54
	// dropped it. Dropping an index a published migration created is safe in a
	// way that editing that migration is not: every database converges on the
	// same schema because the drop is its own ordered step.
}

// TestNoRedundantIndexes fails when a non-unique index's key columns are a
// prefix of a UNIQUE index on the same table with the same predicate.
//
// Such an index can never serve a query the unique one cannot, so it is pure
// write amplification on every INSERT and UPDATE of that table — on the money
// path, where write latency is what a lease holder pays for.
//
// This is checked against the BUILT SCHEMA rather than by reading the migration
// SQL, because reading the SQL gets it wrong. A prior text-based pass over this
// same schema reported ten redundant indexes; the catalog says seven. Three of
// its claims were covered only by a PARTIAL unique index, which subsumes
// nothing, and would have been deleted on false evidence.
func TestNoRedundantIndexes(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	var rows []struct {
		TableName string `gorm:"column:table_name"`
		Redundant string `gorm:"column:redundant"`
		Covering  string `gorm:"column:covering"`
	}
	if err := db.Raw(`
		WITH idx AS (
			SELECT c.relname AS table_name,
			       i.relname AS index_name,
			       x.indisunique,
			       pg_get_expr(x.indpred, x.indrelid) AS predicate,
			       x.indrelid,
			       string_to_array(x.indkey::text, ' ') AS keys
			  FROM pg_index x
			  JOIN pg_class i ON i.oid = x.indexrelid
			  JOIN pg_class c ON c.oid = x.indrelid
			  JOIN pg_namespace n ON n.oid = c.relnamespace
			 WHERE n.nspname = 'public' AND x.indexprs IS NULL
		)
		SELECT r.table_name, r.index_name AS redundant, u.index_name AS covering
		  FROM idx r
		  JOIN idx u ON u.indrelid = r.indrelid AND u.index_name <> r.index_name
		 WHERE NOT r.indisunique
		   AND u.indisunique
		   -- Identical predicates only. A partial unique index constrains a
		   -- subset of rows and cannot serve lookups outside it.
		   AND r.predicate IS NOT DISTINCT FROM u.predicate
		   AND array_length(r.keys, 1) <= array_length(u.keys, 1)
		   AND u.keys[1:array_length(r.keys, 1)] = r.keys
		 ORDER BY r.table_name, r.index_name
	`).Scan(&rows).Error; err != nil {
		t.Fatalf("query the index catalog: %v", err)
	}

	var unexpected []string
	seen := map[string]bool{}
	for _, row := range rows {
		seen[row.Redundant] = true
		if _, known := knownRedundantIndexes[row.Redundant]; known {
			continue
		}
		unexpected = append(unexpected, fmt.Sprintf(
			"  %s on %s is fully covered by %s", row.Redundant, row.TableName, row.Covering))
	}
	if len(unexpected) > 0 {
		sort.Strings(unexpected)
		t.Fatalf("redundant indexes found:\n%s\n\nDrop them, or add to knownRedundantIndexes "+
			"with the reason they must stay.", strings.Join(unexpected, "\n"))
	}

	// The allowlist must not outlive its entries. A stale exemption is a claim
	// about the schema that stopped being true, and the next reader believes it.
	for name := range knownRedundantIndexes {
		if !seen[name] {
			t.Fatalf("knownRedundantIndexes lists %q, but it is no longer redundant "+
				"(or no longer exists). Remove the entry.", name)
		}
	}
}
