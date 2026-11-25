package repositories_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"

	"fiatless/internal/testutil"
)

var knownRedundantIndexes = map[string]string{
	"idx_blockchains_chain_id": "migration 1 is published; editing it would diverge new deployments from existing ones",
}

// Redundant: a non-unique index whose keys prefix a UNIQUE index with the same predicate.
func TestNoRedundantIndexes(t *testing.T) {
	t.Parallel()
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

	for name := range knownRedundantIndexes {
		if !seen[name] {
			t.Fatalf("knownRedundantIndexes lists %q, but it is no longer redundant "+
				"(or no longer exists). Remove the entry.", name)
		}
	}
}
