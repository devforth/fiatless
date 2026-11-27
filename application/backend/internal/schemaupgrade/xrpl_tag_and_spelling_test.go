package schemaupgrade

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

const (
	xrplTagSlug      = "_an_xrpl_transfer_pays_a_payout_only_with_its_destination_tag"
	xrplSpellingSlug = "_xrpl_hashes_take_rippleds_spelling"
	// The one arm 152 adds to the shared transfer match, as the catalog prints it.
	xrplTagArm = "\n                -- XRPL names a payout by its destination tag and destination as well.\n" +
		"                AND (runtime.namespace IS DISTINCT FROM 'xrpl'\n" +
		"                     OR public.xrpl_transfer_names_payout(p_withdrawal_id, p_transaction_id))"
)

type xrplCatalog struct {
	movement, sweepHash, feeShape string
	tagFunction                   bool
}

func readXRPLCatalog(t *testing.T, tx *gorm.DB) xrplCatalog {
	t.Helper()
	var read xrplCatalog
	if err := tx.Raw(`
		SELECT pg_get_functiondef('public.withdrawal_transfer_movement(uuid,uuid)'::regprocedure),
		       (SELECT pg_get_constraintdef(oid) FROM pg_constraint
		         WHERE conname = 'xrpl_sweep_transaction_intents_transaction_hash_check'),
		       (SELECT pg_get_constraintdef(oid) FROM pg_constraint WHERE conname = 'ck_evm_sweep_native_plans_fee_shape'),
		       to_regprocedure('public.xrpl_transfer_names_payout(uuid,uuid)') IS NOT NULL`).Row().
		Scan(&read.movement, &read.sweepHash, &read.feeShape, &read.tagFunction); err != nil {
		t.Fatalf("read the catalog: %v", err)
	}
	return read
}

// swapOnce replaces the one occurrence of old at or after from, or fails.
func swapOnce(t *testing.T, text, from, old, replacement string) string {
	t.Helper()
	start := strings.Index(text, from)
	if start < 0 || strings.Count(text[start:], old) < 1 {
		t.Fatalf("%q after %q not found in %s", old, from, text)
	}
	return text[:start] + strings.Replace(text[start:], old, replacement, 1)
}

// prove-reversible cannot see this: its up-one re-applies 152 and 153 before the dump. Their rollbacks must leave the
// catalog as it stood before them: the text 153 left with exactly what the two versions changed taken back.
func TestTheXRPLTagAndSpellingRollbacksRestoreTheCatalog(t *testing.T) {
	up := migrationBySlug(t, xrplTagSlug, "up")
	version, err := strconv.ParseUint(up[:strings.Index(up, "_")], 10, 64)
	if err != nil {
		t.Fatal(err)
	}
	db := testutil.NewPostgresDB(t)
	rolledBack := errors.New("rolled back")
	err = db.Transaction(func(tx *gorm.DB) error {
		// A later version may rewrite these too: start from the catalog 153 left.
		if err := tx.Exec(testutil.ConcatenatedDownMigrationsFrom(t, version+2)).Error; err != nil {
			return err
		}
		head := readXRPLCatalog(t, tx)
		if strings.Count(head.movement, xrplTagArm) != 1 || !head.tagFunction {
			t.Errorf("153's transfer match does not hold 152's arm once:\n%s", head.movement)
			return rolledBack
		}
		want := xrplCatalog{
			movement: strings.Replace(head.movement, xrplTagArm, "", 1),
			sweepHash: swapOnce(t, swapOnce(t, head.sweepHash, "", `'^[0-9A-F]{64}$'`, `'^0x[0-9a-f]{64}$'`),
				"<>", `repeat('0'::text, 64))`, `('0x'::text || repeat('0'::text, 64)))`),
			feeShape: swapOnce(t, head.feeShape, "((fee_mode)::text = 'xrpl_drops'::text)",
				`(fee_observed_block_hash ~ '^[0-9A-F]{64}$'::text) AND (fee_observed_block_hash <> '`+
					strings.Repeat("0", 64)+`'::text)`,
				`(fee_observed_block_hash ~ '^0x[0-9a-f]{64}$'::text) AND (fee_observed_block_hash <> '0x`+
					strings.Repeat("0", 64)+`'::text)`),
		}
		for _, slug := range []string{xrplSpellingSlug, xrplTagSlug} {
			if err := tx.Exec(migrationBody(t, migrationBySlug(t, slug, "down"))).Error; err != nil {
				return err
			}
		}
		if got := readXRPLCatalog(t, tx); got != want {
			t.Errorf("the rollbacks leave\n%+v\nwant\n%+v", got, want)
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("roll back to version %d: %v", version-1, err)
	}
}

// 153 respells no stored row: one in the old spelling is refused by name, and rippled's own passes.
func TestTheXRPLSpellingRefusesAnOldSpelledRowByName(t *testing.T) {
	text := migrationText(t, migrationBySlug(t, xrplSpellingSlug, "up"))
	start, end := strings.Index(text, "DO $spelling$"), strings.Index(text, "$spelling$;")
	if start < 0 || end < start {
		t.Fatal("153 holds no spelling guard")
	}
	guard := text[start : end+len("$spelling$;")]
	db := testutil.NewPostgresDB(t)
	coinID, chainID, network := uuid.New(), uuid.New(), uuid.New()
	suffix := network.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'XRP', 'XRP')`,
		coinID, "xrp-"+suffix)
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'XRPL', 'XRP', ?, true)`, chainID, "xrpl-"+suffix, coinID)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'XRPL spelling test', 'XRP', 'testnet')`, network, chainID)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: network, Namespace: "xrpl", Reference: "1", NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "xrpl spelling test", VerificationSource: "test",
	}}, "xrpl-spelling-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	block := func(position int, hash string) {
		testutil.MustExec(t, db, `INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality) VALUES (?, ?, ?, ?, NULL, now(), 'canonical', 'finalized')`, uuid.New(), network, position, hash)
	}
	block(1, strings.Repeat("AB", 32))
	if err := db.Exec(guard).Error; err != nil {
		t.Fatalf("rippled's spelling refused: %v", err)
	}
	block(2, "0x"+strings.Repeat("cd", 32))
	err := db.Exec(guard).Error
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || refused.Code != "55000" ||
		!strings.Contains(refused.Message, "public.chain_blocks.block_hash still holds one spelled 0x-style") {
		t.Fatalf("an old-spelled XRPL block = %v, want 55000 naming public.chain_blocks.block_hash", err)
	}
}
