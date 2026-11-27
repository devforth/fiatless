package schemaupgrade

import (
	"sort"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

const sweepsAreWithdrawalsSlug = "_sweeps_are_withdrawals"

// Every function, view, constraint, index, trigger, column and grant of the public schema, by name. Column order is
// left out: a rollback re-adds a dropped column last.
func publicCatalog(t *testing.T, db *gorm.DB) map[string]string {
	t.Helper()
	var rows []struct {
		Name       string `gorm:"column:name"`
		Definition string `gorm:"column:definition"`
	}
	if err := db.Raw(`
		SELECT 'function ' || p.oid::regprocedure::text AS name, pg_get_functiondef(p.oid) AS definition
		  FROM pg_proc AS p WHERE p.pronamespace = 'public'::regnamespace AND p.prokind IN ('f', 'p')
		UNION ALL
		SELECT 'view ' || c.relname, pg_get_viewdef(c.oid) || ' ' || COALESCE(c.relacl::text, '')
		  FROM pg_class AS c WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('v', 'm')
		UNION ALL
		SELECT 'table ' || c.relname, COALESCE(c.relacl::text, '')
		  FROM pg_class AS c WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p')
		UNION ALL
		SELECT 'constraint ' || con.conrelid::regclass::text || '.' || con.conname, pg_get_constraintdef(con.oid)
		  FROM pg_constraint AS con WHERE con.connamespace = 'public'::regnamespace
		UNION ALL
		SELECT 'index ' || i.indexrelid::regclass::text, pg_get_indexdef(i.indexrelid)
		  FROM pg_index AS i JOIN pg_class AS c ON c.oid = i.indexrelid
		 WHERE c.relnamespace = 'public'::regnamespace
		UNION ALL
		SELECT 'trigger ' || tg.tgrelid::regclass::text || '.' || tg.tgname, pg_get_triggerdef(tg.oid)
		  FROM pg_trigger AS tg JOIN pg_class AS c ON c.oid = tg.tgrelid
		 WHERE c.relnamespace = 'public'::regnamespace AND NOT tg.tgisinternal
		UNION ALL
		SELECT 'column ' || c.relname || '.' || a.attname,
		       format_type(a.atttypid, a.atttypmod) || ' notnull=' || a.attnotnull || ' default=' ||
		       COALESCE(pg_get_expr(d.adbin, d.adrelid), '') || ' acl=' || COALESCE(a.attacl::text, '')
		  FROM pg_attribute AS a
		  JOIN pg_class AS c ON c.oid = a.attrelid
		  LEFT JOIN pg_attrdef AS d ON d.adrelid = a.attrelid AND d.adnum = a.attnum
		 WHERE c.relnamespace = 'public'::regnamespace AND c.relkind IN ('r', 'p', 'v', 'm')
		   AND a.attnum > 0 AND NOT a.attisdropped`).Scan(&rows).Error; err != nil {
		t.Fatalf("read the catalog: %v", err)
	}
	catalog := make(map[string]string, len(rows))
	for _, row := range rows {
		catalog[row.Name] = row.Definition
	}
	return catalog
}

// prove-reversible cannot see this: its up-one re-applies the version before the dump. The rollback must leave the
// catalog exactly as the versions before it built it.
func TestTheSweepsAreWithdrawalsRollbackRestoresTheCatalogBeforeIt(t *testing.T) {
	t.Parallel()
	up, down := migrationBySlug(t, sweepsAreWithdrawalsSlug, "up"), migrationBySlug(t, sweepsAreWithdrawalsSlug, "down")
	version, err := strconv.Atoi(up[:strings.Index(up, "_")])
	if err != nil {
		t.Fatal(err)
	}
	db, err := gorm.Open(postgres.Open(testutil.NewEmptyPostgresDatabase(t)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if plain, err := db.DB(); err == nil {
			_ = plain.Close()
		}
	}()
	// golang-migrate's own table, which a migration grants on.
	testutil.MustExec(t, db, `CREATE TABLE public.schema_migrations (version bigint NOT NULL PRIMARY KEY, dirty boolean NOT NULL)`)
	for _, name := range upMigrationsBefore(t, version) {
		if err := db.Exec(migrationText(t, name)).Error; err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
	}
	before := publicCatalog(t, db)
	for _, name := range []string{up, down} {
		if err := db.Exec(migrationText(t, name)).Error; err != nil {
			t.Fatalf("apply %s: %v", name, err)
		}
	}
	after := publicCatalog(t, db)
	var differences []string
	for name, definition := range before {
		if restored, ok := after[name]; !ok {
			differences = append(differences, "gone: "+name)
		} else if restored != definition {
			differences = append(differences, "changed: "+name+"\n"+restored+"\nwas\n"+definition)
		}
	}
	for name := range after {
		if _, ok := before[name]; !ok {
			differences = append(differences, "left behind: "+name)
		}
	}
	sort.Strings(differences)
	if len(differences) > 0 {
		t.Fatalf("the rollback leaves %d differences from version %d:\n%s", len(differences), version-1,
			strings.Join(differences[:min(len(differences), 8)], "\n"))
	}
}
