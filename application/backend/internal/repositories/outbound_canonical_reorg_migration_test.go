package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"gorm.io/gorm"
)

func TestOutboundCanonicalReorgMigrationRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	assertOutboundCanonicalReorgMigrationContract(t, db, true)

	testutil.ApplyDownMigrationsFrom(t, db, 14)
	assertOutboundCanonicalReorgMigrationContract(t, db, false)

	testutil.ApplyUpMigrationsFrom(t, db, 14)
	assertOutboundCanonicalReorgMigrationContract(t, db, true)
}

func assertOutboundCanonicalReorgMigrationContract(t *testing.T, db *gorm.DB, present bool) {
	t.Helper()

	var tableExists bool
	if err := db.Raw(`SELECT to_regclass('outbound_canonical_reorg_cases') IS NOT NULL`).Scan(&tableExists).Error; err != nil {
		t.Fatal(err)
	}
	if tableExists != present {
		t.Fatalf("outbound canonical reorg cases table present = %t, want %t", tableExists, present)
	}
	if !present {
		var functionExists bool
		if err := db.Raw(`SELECT to_regprocedure('protect_outbound_canonical_reorg_case()') IS NOT NULL`).Scan(&functionExists).Error; err != nil {
			t.Fatal(err)
		}
		if functionExists {
			t.Fatal("outbound canonical reorg case guard survived migration 14 down")
		}
		return
	}

	var generationUnique, formerBlockUnique bool
	if err := db.Raw(`
		SELECT EXISTS (
		         SELECT 1 FROM pg_constraint
		          WHERE conrelid = 'outbound_canonical_reorg_cases'::regclass
		            AND conname = 'uq_outbound_canonical_reorg_case_generation'
		            AND contype = 'u'
		       ) AS generation_unique,
		       EXISTS (
		         SELECT 1 FROM pg_constraint
		          WHERE conrelid = 'outbound_canonical_reorg_cases'::regclass
		            AND conname = 'uq_outbound_canonical_reorg_case_former_block'
		            AND contype = 'u'
		       ) AS former_block_unique
	`).Row().Scan(&generationUnique, &formerBlockUnique); err != nil {
		t.Fatal(err)
	}
	if !generationUnique || formerBlockUnique {
		t.Fatalf("canonical reorg uniqueness = generation:%t former-block:%t", generationUnique, formerBlockUnique)
	}

	var guardDefinition string
	if err := db.Raw(`
		SELECT pg_get_functiondef(proc.oid)
		  FROM pg_proc proc
		  JOIN pg_namespace namespace ON namespace.oid = proc.pronamespace
		 WHERE namespace.nspname = current_schema()
		   AND proc.proname = 'protect_outbound_canonical_reorg_case'
	`).Row().Scan(&guardDefinition); err != nil {
		t.Fatal(err)
	}
	for _, required := range []string{
		"canonical reappearance requires the exact confirmed transaction and canonical inclusion",
		"canonical reorg resolution requires complete append-only compensation evidence",
	} {
		if !strings.Contains(guardDefinition, required) {
			t.Fatalf("outbound canonical reorg guard lacks %q", required)
		}
	}
	if strings.Contains(guardDefinition, "OLD.status = 'operator_attention' AND NEW.status = 'resolved'") {
		t.Fatal("operator-attention canonical reorg cases remain directly resolvable")
	}
}
