// Package schemaupgrade tests that an upgraded database matches a fresh install of the frozen baseline.
package schemaupgrade

// Read from pg_catalog, never migration text, which hides what is live (CREATE OR REPLACE, defaults).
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

	// A repair's ADD COLUMN lands last, while a fresh install has the column in the middle.
	{"column order", `
SELECT 'COLUMNORDER|' || c.relname || '|' || a.attnum::text || '|' || a.attname
  FROM pg_class c
  JOIN pg_namespace n ON n.oid = c.relnamespace
  JOIN pg_attribute a ON a.attrelid = c.oid
 WHERE n.nspname = 'public' AND c.relkind IN ('r','v','m','p')
   AND a.attnum > 0 AND NOT a.attisdropped`},

	// pg_get_viewdef omits reloptions, yet security_invoker and check_option are semantics.
	// Gaps: whitespace in quoted literals is flattened; a matview's populated state is not compared.
	{"view definitions", `
SELECT 'VIEWDEF|' || c.relname || '|' ||
       btrim(regexp_replace(pg_get_viewdef(c.oid, true), '\s+', ' ', 'g')) ||
       '|opts=' || COALESCE(
           (SELECT string_agg(o, ',' ORDER BY o) FROM unnest(c.reloptions) AS o),
           '')
  FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace
 WHERE n.nspname = 'public' AND c.relkind IN ('v','m')`},

	// pg_get_constraintdef prints the normalized body: what the constraint means, not how it was spelled.
	{"constraints", `
SELECT 'CONSTRAINT|' || COALESCE(rel.relname, '') || '|' || con.conname || '|' ||
       con.contype::text || '|' || pg_get_constraintdef(con.oid) ||
       '|deferrable=' || con.condeferrable::text || '|validated=' || con.convalidated::text
  FROM pg_constraint con
  JOIN pg_namespace n ON n.oid = con.connamespace
  LEFT JOIN pg_class rel ON rel.oid = con.conrelid
 WHERE n.nspname = 'public'`},

	// pg_get_constraintdef omits default FK match and action types.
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

	// Newlines flattened so a failure prints one line per function.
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

	// Default privileges live on the role, not on any object, so nothing else catches them.
	{"default privileges", `
SELECT 'DEFACL|' || COALESCE(pg_get_userbyid(d.defaclrole), '?') || '|' ||
       d.defaclobjtype::text || '|' ||
       COALESCE(pg_get_userbyid(a.grantee_oid), 'PUBLIC') || '|' || a.privilege_type
  FROM pg_default_acl d
 CROSS JOIN LATERAL aclexplode(d.defaclacl) AS a(grantor, grantee_oid, privilege_type, is_grantable)`},

	// No sequence probe: every key is a UUID; "relations" includes relkind 'S' to notice a future one.

	{"comments", `
SELECT 'COMMENT|' || c.relname || '|' || COALESCE(a.attname, '') || '|' || d.description
  FROM pg_description d
  JOIN pg_class c ON c.oid = d.objoid
  JOIN pg_namespace n ON n.oid = c.relnamespace
  LEFT JOIN pg_attribute a ON a.attrelid = c.oid AND a.attnum = d.objsubid AND d.objsubid > 0
 WHERE n.nspname = 'public'`},

	// Seed data no schema probe sees; timestamps are left out because they are stamped at apply time.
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
