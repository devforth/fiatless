package schemaupgrade

import (
	"testing"

	"fiatless/internal/testutil"
)

// Almost every role test in this repo runs through testutil.WithPostgresRole,
// which reaches the restricted identity with SET ROLE from the bootstrap
// superuser. That is sound for one reason only: PostgreSQL resolves privilege
// checks -- and every identity predicate this schema writes -- against
// current_user, which SET ROLE changes.
//
// session_user it does not change. A function that branches on session_user
// sees the superuser under the harness and the deployment role in production,
// so the test agrees with whichever answer the code gives and proves nothing.
// It is the worst shape of wrong: a green suite over a branch that has never
// once been taken the way it runs.
//
// The schema had twenty such triggers until the fiatless_sweep_writer role was
// deleted; they read pg_has_role(session_user, 'fiatless_sweep_writer',
// 'MEMBER'), which is true for a superuser and was the whole reason the harness
// was suspect. Today the count is zero and the harness is honest. This test is
// what keeps it that way: the day someone writes session_user back into a
// function body, a view or a CHECK, this fails and names it, rather than the
// role tests quietly going blind.
//
// The two-argument pg_has_role(role, privilege) form is deliberately not
// flagged -- it defaults to current_user, which SET ROLE does set.
func TestNoSchemaObjectBranchesOnSessionUser(t *testing.T) {
	t.Cleanup(startPostgres(t))
	db := testutil.NewPostgresDB(t)

	// Comments are stripped before matching: prose naming session_user -- this
	// file's own rationale, repeated in a migration -- is not a branch on it.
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

	// A total count is the wrong non-vacuity check: if the function arm alone
	// broke -- the arm that matters, since triggers are where an identity branch
	// would live -- the total would barely move and a clean result would still
	// read as clean. Each arm is counted separately.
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
	// Measured 2026-09-22: function 141, view 5, constraint 2142, default 256,
	// index 354. Floored well below each to leave
	// room for ordinary deletion. Shrink-only: raise a floor when the schema
	// grows, never lower one to make a red test green.
	for kind, floor := range map[string]int64{
		"function": 100, "view": 4, "constraint": 1500, "default": 180, "index": 250,
	} {
		if seen[kind] < floor {
			t.Errorf("scanned %d %s sources, want at least %d: that arm of the "+
				"catalog query stopped seeing the schema, so its clean result "+
				"means nothing", seen[kind], kind, floor)
		}
	}
}
