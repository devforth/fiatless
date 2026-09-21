// Package schemaupgrade holds the migration-stream equivalence tests: a
// database upgraded through the historical migration files must end up with
// the same schema as one installed fresh from the frozen baseline (migrations
// 1-8); later versions are forward evolution and out of scope. Test-only.
package schemaupgrade

// catalogProbe is one comparison dimension: each query returns one text column
// and the test compares the two databases' sorted result sets verbatim.
// Everything is read from pg_catalog, never from migration SQL text, which
// hides what is live (CREATE OR REPLACE, column- vs table-level CHECK, defaults).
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

	// Ordinal position is how a repair betrays itself: ADD COLUMN lands at the
	// end of the table while a fresh install has the column in the middle.
	{"column order", `
SELECT 'COLUMNORDER|' || c.relname || '|' || a.attnum::text || '|' || a.attname
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_attribute a ON a.attrelid = c.oid
 WHERE n.nspname = 'public' AND c.relkind IN ('r','v','m','p')
   AND a.attnum > 0 AND NOT a.attisdropped`},

	// A view's body, which "relations" and "columns" do not see: a WHERE clause
	// can change with the name and output columns unchanged, and CREATE OR
	// REPLACE hides an in-place edit. pg_get_viewdef renders the parse tree, so
	// two views that mean the same thing print identically. reloptions are in
	// the same row because pg_get_viewdef omits them and they are semantics:
	// security_invoker is a privilege boundary, check_option validates writes.
	// Accepted gaps: the whitespace collapse also flattens whitespace inside
	// quoted literals (no view body has one); only schema public is compared;
	// a materialised view's populated state is not, since REFRESH toggles it.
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

	// Foreign-key match/action types are omitted by pg_get_constraintdef when
	// they are the default.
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

	// Column-level grants are separate ACLs a relation-level comparison misses.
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

	// Default privileges live on the role, not on any object, so nothing else
	// catches them.
	{"default privileges", `
SELECT 'DEFACL|' || COALESCE(pg_get_userbyid(d.defaclrole), '?') || '|' ||
       d.defaclobjtype::text || '|' ||
       COALESCE(pg_get_userbyid(a.grantee_oid), 'PUBLIC') || '|' || a.privilege_type
  FROM pg_default_acl d
 CROSS JOIN LATERAL aclexplode(d.defaclacl) AS a(grantor, grantee_oid, privilege_type, is_grantable)`},

	// No sequence probe: every key is a UUID, so pg_sequence is empty. The
	// "relations" probe includes relkind 'S', so a future sequence is noticed.

	{"comments", `
SELECT 'COMMENT|' || c.relname || '|' || COALESCE(a.attname, '') || '|' || d.description
  FROM pg_description d
  JOIN pg_class c ON c.oid = d.objoid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = d.objsubid AND d.objsubid > 0
 WHERE n.nspname = 'public'`},

	// A seed that differs between the two streams is a data divergence no schema
	// probe can see; created_at and updated_at are stamped at apply time. This
	// used to read the seeded default project; admin_roles' security_admin row
	// is what carries seeded content now.
	{"seeded rows", `
SELECT 'SEED|admin_roles|' || r.name || '|' || r.permissions::text
  FROM public.admin_roles r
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
