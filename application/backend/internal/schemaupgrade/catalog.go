// Package schemaupgrade holds the migration-stream equivalence tests: a
// database that upgraded through the pinned historical migration files must end
// up with the same schema as one installed fresh from the frozen baseline range,
// migrations 1-8. Version 9 onward is forward evolution that is SUPPOSED to move
// the schema away from the audited one, so it is deliberately out of scope —
// comparing the whole directory would fail by construction on every new migration.
//
// It is test-only. This file carries just the pg_catalog queries the tests
// compare, because they are long and their exact shape is the whole argument.
package schemaupgrade

// catalogProbe is one comparison dimension. Each query returns exactly one text
// column; the test compares the two databases' sorted result sets verbatim.
//
// Everything is read from pg_catalog rather than from the migration SQL. This
// project has been wrong three times out of ten reading SQL text: CREATE OR
// REPLACE hides which definition is live, a column-level CHECK and a table-level
// one with the same expression are the same catalog row, and MATCH SIMPLE is a
// default that never appears in the file that relies on it.
type catalogProbe struct {
	name  string
	query string
}

var catalogProbes = []catalogProbe{
	{"relations", `
SELECT 'RELATION|' || c.relkind::text || '|' || c.relname
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'public' AND c.relkind IN ('r','v','m','p','S')`},

	{"columns", `
SELECT 'COLUMN|' || c.relname || '|' || a.attname || '|' ||
       format_type(a.atttypid, a.atttypmod) || '|notnull=' || a.attnotnull::text ||
       '|default=' || COALESCE(pg_get_expr(d.adbin, d.adrelid), '') ||
       '|identity=' || a.attidentity::text || '|generated=' || a.attgenerated::text
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_attribute a ON a.attrelid = c.oid
  LEFT JOIN pg_attrdef d ON d.adrelid = c.oid AND d.adnum = a.attnum
 WHERE n.nspname = 'public' AND c.relkind IN ('r','v','m','p')
   AND a.attnum > 0 AND NOT a.attisdropped`},

	// Ordinal position matters because it is how a repair betrays itself: a
	// forward migration that fixes a column with ADD COLUMN lands it at the end
	// of the table, while a fresh install has it in the middle. Same name, same
	// type, different tuple layout.
	{"column order", `
SELECT 'COLUMNORDER|' || c.relname || '|' || a.attnum::text || '|' || a.attname
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_attribute a ON a.attrelid = c.oid
 WHERE n.nspname = 'public' AND c.relkind IN ('r','v','m','p')
   AND a.attnum > 0 AND NOT a.attisdropped`},

	// A view's BODY, which "relations" and "columns" do not compare: they see the
	// name and the output columns, and a view whose WHERE clause changed has both
	// of those unchanged. The AUDITED stream reached for CREATE OR REPLACE on a
	// view, which is exactly the shape that hides an in-place edit — the upgraded
	// database keeps whichever body it last ran, and nothing on either side says
	// which one that was. The compact baseline does not: it declares its views
	// once. This probe guards the shape, not a count, because the count was
	// wrong here twice over — the comment said "two of its views across three
	// migrations" when exactly ONE view was ever replaced, by two statements.
	//
	// pg_get_viewdef renders the parse tree rather than the submitted text, so
	// two views that MEAN the same thing print identically however they were
	// spelled.
	//
	// reloptions are compared in the SAME row because pg_get_viewdef omits them
	// entirely, and they are view SEMANTICS rather than decoration:
	// security_invoker decides whose privileges apply to the underlying tables —
	// and these views are granted to the runtime role, so it is a privilege
	// boundary — while check_option decides whether writes through the view are
	// validated. Without this, adding WITH (security_barrier = true) to a
	// migration's CREATE VIEW in place compares equal on all sixteen dimensions.
	// Same reasoning as "foreign key match and actions" below, which exists
	// because pg_get_constraintdef omits defaults.
	//
	// THREE ACCEPTED EXCEPTIONS, recorded here because the clause requires zero
	// UNDOCUMENTED ones. Said TWO over a list of three until 2026-08-15 -- the
	// third was added and documented, and the count above it was not. Nothing
	// was undocumented, so the argument held; the count is simply the part of
	// this comment that nothing reads.
	//
	//  1. The whitespace collapse also flattens whitespace INSIDE quoted
	//     literals, so `SELECT 'a  b'` and `SELECT 'a b'` compare equal. An
	//     earlier version of this comment claimed the collapse "cannot make two
	//     different bodies equal", which is false. It is accepted because no
	//     view body in this schema contains a literal with internal whitespace;
	//     if one ever does, narrow the regexp rather than widen this note.
	//  2. The comparison is schema-public-only, because no migration creates a
	//     view anywhere else. A view outside public would go unreported.
	//  3. A materialised view's POPULATED state (pg_class.relispopulated) is
	//     deliberately uncompared. REFRESH toggles it at runtime rather than
	//     through a migration, so comparing it would report divergence between
	//     two databases that were built identically — the same reason the seed
	//     counts below carry no signal. There are no materialised views today;
	//     if a migration ever creates one, revisit this.
	{"view definitions", `
SELECT 'VIEWDEF|' || c.relname || '|' ||
       btrim(regexp_replace(pg_get_viewdef(c.oid, true), '\s+', ' ', 'g')) ||
       '|opts=' || COALESCE(
           (SELECT string_agg(o, ',' ORDER BY o) FROM unnest(c.reloptions) AS o),
           '')
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'public' AND c.relkind IN ('v','m')`},

	// pg_get_constraintdef prints the normalized CHECK body, so this compares
	// what the constraint MEANS, not how the migration spelled it.
	{"constraints", `
SELECT 'CONSTRAINT|' || COALESCE(rel.relname, '') || '|' || con.conname || '|' ||
       con.contype::text || '|' || pg_get_constraintdef(con.oid) ||
       '|deferrable=' || con.condeferrable::text || '|validated=' || con.convalidated::text
  FROM pg_constraint con
  JOIN pg_namespace n ON n.oid = con.connamespace
  LEFT JOIN pg_class rel ON rel.oid = con.conrelid
 WHERE n.nspname = 'public'`},

	// Foreign-key match/action types are not in pg_get_constraintdef when they
	// are the default, and migration 14's edit turned on the default explicitly.
	{"foreign key match and actions", `
SELECT 'FKMATCH|' || con.conname || '|' || con.confmatchtype::text || '|' ||
       con.confupdtype::text || '|' || con.confdeltype::text
  FROM pg_constraint con
  JOIN pg_namespace n ON n.oid = con.connamespace
 WHERE n.nspname = 'public' AND con.contype = 'f'`},

	{"indexes", `
SELECT 'INDEX|' || i.indexrelid::regclass::text || '|' || pg_get_indexdef(i.indexrelid)
  FROM pg_index i
  JOIN pg_class c ON c.oid = i.indrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'public'`},

	{"triggers", `
SELECT 'TRIGGER|' || c.relname || '|' || t.tgname || '|' || pg_get_triggerdef(t.oid) ||
       '|enabled=' || t.tgenabled::text
  FROM pg_trigger t
  JOIN pg_class c ON c.oid = t.tgrelid
  JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'public' AND NOT t.tgisinternal`},

	// The full definition, newlines flattened so a failure prints one line per
	// function. This is where an unrepaired guard body shows up.
	{"functions", `
SELECT 'FUNCTION|' || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')|' ||
       replace(pg_get_functiondef(p.oid), E'\n', ' ~ ')
  FROM pg_proc p JOIN pg_namespace n ON n.oid = p.pronamespace
 WHERE n.nspname = 'public'`},

	{"relation grants", `
SELECT 'RELGRANT|' || c.relname || '|' ||
       COALESCE(pg_get_userbyid(a.grantee_oid), 'PUBLIC') || '|' || a.privilege_type
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
 CROSS JOIN LATERAL aclexplode(COALESCE(c.relacl, acldefault('r', c.relowner)))
            AS a(grantor, grantee_oid, privilege_type, is_grantable)
 WHERE n.nspname = 'public' AND c.relkind IN ('r','v','m','p','S')`},

	// Column-level grants are separate ACLs and migration 61 uses one
	// (GRANT UPDATE (completed_at)). A relation-level comparison alone misses it.
	{"column grants", `
SELECT 'COLGRANT|' || c.relname || '|' || att.attname || '|' ||
       COALESCE(pg_get_userbyid(a.grantee_oid), 'PUBLIC') || '|' || a.privilege_type
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_attribute att ON att.attrelid = c.oid AND att.attnum > 0 AND NOT att.attisdropped
 CROSS JOIN LATERAL aclexplode(att.attacl) AS a(grantor, grantee_oid, privilege_type, is_grantable)
 WHERE n.nspname = 'public' AND att.attacl IS NOT NULL`},

	{"function grants", `
SELECT 'FUNCGRANT|' || p.proname || '(' || pg_get_function_identity_arguments(p.oid) || ')|' ||
       COALESCE(pg_get_userbyid(a.grantee_oid), 'PUBLIC') || '|' || a.privilege_type
  FROM pg_proc p
  JOIN pg_namespace n ON n.oid = p.pronamespace
 CROSS JOIN LATERAL aclexplode(COALESCE(p.proacl, acldefault('f', p.proowner)))
            AS a(grantor, grantee_oid, privilege_type, is_grantable)
 WHERE n.nspname = 'public'`},

	{"schema grants", `
SELECT 'SCHEMAGRANT|' || n.nspname || '|' ||
       COALESCE(pg_get_userbyid(a.grantee_oid), 'PUBLIC') || '|' || a.privilege_type
  FROM pg_namespace n
 CROSS JOIN LATERAL aclexplode(COALESCE(n.nspacl, acldefault('n', n.nspowner)))
            AS a(grantor, grantee_oid, privilege_type, is_grantable)
 WHERE n.nspname = 'public'`},

	// Migration 24's default privileges decide what a FUTURE table is reachable
	// by. They live on the role, not on any object, so nothing else catches them.
	{"default privileges", `
SELECT 'DEFACL|' || COALESCE(pg_get_userbyid(d.defaclrole), '?') || '|' ||
       d.defaclobjtype::text || '|' ||
       COALESCE(pg_get_userbyid(a.grantee_oid), 'PUBLIC') || '|' || a.privilege_type
  FROM pg_default_acl d
 CROSS JOIN LATERAL aclexplode(d.defaclacl) AS a(grantor, grantee_oid, privilege_type, is_grantable)`},

	// No sequence probe. Every key in this schema is a UUID, so pg_sequence is
	// empty and a probe over it would compare nothing while looking like
	// coverage. The "relations" probe already includes relkind 'S', so the day a
	// migration adds a sequence its existence is compared; add the parameter
	// probe then, with rows to compare.

	{"comments", `
SELECT 'COMMENT|' || c.relname || '|' || COALESCE(a.attname, '') || '|' || d.description
  FROM pg_description d
  JOIN pg_class c ON c.oid = d.objoid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = d.objsubid AND d.objsubid > 0
 WHERE n.nspname = 'public'`},

	// Accounting invariant: migrations seed rows, and a seed that differs between
	// the two streams is a data divergence no schema probe can see. created_at and
	// updated_at are excluded because they are stamped by the clock at apply time.
	{"seeded rows", `
SELECT 'SEED|projects|' || p.id::text || '|' || p.slug || '|' || p.name || '|' ||
       p.status || '|' || p.metadata::text
  FROM public.projects p
UNION ALL
SELECT 'SEEDCOUNT|' || t.table_name || '|' || t.n::text
  FROM (
      SELECT 'chain_assets'::text AS table_name, count(*) AS n FROM public.chain_assets
      UNION ALL SELECT 'chain_asset_states', count(*) FROM public.chain_asset_states
      UNION ALL SELECT 'project_chain_transaction_roles', count(*)
                  FROM public.project_chain_transaction_roles
      UNION ALL SELECT 'blockchains', count(*) FROM public.blockchains
      UNION ALL SELECT 'chains', count(*) FROM public.chains
      UNION ALL SELECT 'coins', count(*) FROM public.coins
  ) t`},
}
