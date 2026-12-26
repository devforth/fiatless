package guards

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The role harness uses SET ROLE, which changes current_user but not session_user, so a branch on
// session_user is never tested as deployed. The two-argument pg_has_role defaults to current_user.
func TestNoSchemaObjectBranchesOnSessionUser(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	// Comments are stripped: prose naming session_user is not a branch on it.
	const sources = `
		WITH raw AS (
		    SELECT 'function' AS kind, p.proname::text AS name, p.prosrc AS body
		      FROM pg_proc AS p
		      JOIN pg_namespace AS n ON n.oid = p.pronamespace
		     WHERE n.nspname = 'public' AND p.prokind = 'f'
		    UNION ALL
		    SELECT 'view', v.viewname::text, v.definition
		      FROM pg_views AS v WHERE v.schemaname = 'public'
		    UNION ALL
		    SELECT 'constraint', c.conname::text, pg_get_constraintdef(c.oid)
		      FROM pg_constraint AS c
		      JOIN pg_namespace AS n ON n.oid = c.connamespace
		     WHERE n.nspname = 'public'
		    UNION ALL
		    SELECT 'default', a.attrelid::regclass::text || '.' || a.attname,
		           pg_get_expr(d.adbin, d.adrelid)
		      FROM pg_attrdef AS d
		      JOIN pg_attribute AS a
		        ON a.attrelid = d.adrelid AND a.attnum = d.adnum
		      JOIN pg_class AS c ON c.oid = d.adrelid
		      JOIN pg_namespace AS n ON n.oid = c.relnamespace
		     WHERE n.nspname = 'public'
		    UNION ALL
		    SELECT 'index', i.indexrelid::regclass::text, pg_get_indexdef(i.indexrelid)
		      FROM pg_index AS i
		      JOIN pg_class AS c ON c.oid = i.indrelid
		      JOIN pg_namespace AS n ON n.oid = c.relnamespace
		     WHERE n.nspname = 'public'
		)
		SELECT kind, name,
		       regexp_replace(
		           regexp_replace(coalesce(body, ''), '/\*.*?\*/', ' ', 'gs'),
		           '--[^' || chr(10) || ']*', ' ', 'g') AS body
		  FROM raw`

	type branch struct {
		Kind string `gorm:"column:kind"`
		Name string `gorm:"column:name"`
	}
	var branches []branch
	if err := db.Raw(`SELECT kind, name FROM (` + sources + `) AS s
	                   WHERE body ~* '\msession_user\M'
	                   ORDER BY kind, name`).Scan(&branches).Error; err != nil {
		t.Fatalf("scan schema sources for session_user: %v", err)
	}
	for _, b := range branches {
		t.Errorf("%s %q branches on session_user; SET ROLE does not change it, so "+
			"testutil.WithPostgresRole cannot tell the deployment roles apart here. "+
			"Read current_user instead, or give this object a test that connects "+
			"with testutil.PostgresRoleDSN.", b.Kind, b.Name)
	}

	// Counted per arm: a broken function arm would barely move a total.
	var counts []struct {
		Kind string `gorm:"column:kind"`
		N    int64  `gorm:"column:n"`
	}
	if err := db.Raw(`SELECT kind, count(*) AS n FROM (` + sources + `) AS s GROUP BY kind`).
		Scan(&counts).Error; err != nil {
		t.Fatalf("count schema sources by kind: %v", err)
	}
	seen := map[string]int64{}
	for _, c := range counts {
		seen[c.Kind] = c.N
	}
	// Floors sit well below the live counts; raise one as the schema grows, lower one only with a migration that drops
	// what it counted.
	for kind, floor := range map[string]int64{
		"function": 100, "view": 4, "constraint": 1400, "default": 180, "index": 250,
	} {
		if seen[kind] < floor {
			t.Errorf("scanned %d %s sources, want at least %d: that arm of the "+
				"catalog query stopped seeing the schema, so its clean result "+
				"means nothing", seen[kind], kind, floor)
		}
	}
}
