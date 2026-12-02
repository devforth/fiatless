package schemaupgrade

import (
	"context"
	"errors"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const transferRefusals = "86_a_refused_asset_reads_unpayable_without_a_custody_reading"

// BEGIN and COMMIT stripped, to run inside the test's own transaction.
func migrationBody(t *testing.T, name string) string {
	t.Helper()
	body := strings.TrimSpace(migrationText(t, name))
	return strings.TrimSuffix(strings.TrimPrefix(body, "BEGIN;"), "COMMIT;")
}

// A mark a custody reading held before the upgrade keeps its time; prove-reversible starts from an empty database.
func TestARefusalMarkOnACustodyReadingMovesWithItsTime(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	rolledBack := errors.New("rolled back")

	err := db.Transaction(func(tx *gorm.DB) error {
		coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
		mustExec(t, tx, `INSERT INTO coins (id, code, name, symbol) VALUES (?, 'trm', 'Refusal Mark', 'TRM')`,
			coinID)
		mustExec(t, tx, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
			VALUES (?, 'trm', 'Refusal Mark Chain', 'TRM', ?, true)`, chainID, coinID)
		mustExec(t, tx, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
			VALUES (?, ?, 'Refusal mark test', 'TRM', 'testnet')`, blockchainID, chainID)
		if err := provisioning.Seed(context.Background(), tx, []provisioning.Network{{
			BlockchainID: blockchainID, Namespace: "tron", Reference: "2b6653dc", NativeDecimals: 6,
			RequiredConfirmations: 2, ProvisioningReason: "refusal mark test", VerificationSource: "test",
		}}, "refusal-mark-test"); err != nil {
			t.Fatalf("provision the network: %v", err)
		}
		// Provisioned on today's schema, which the rollbacks carry back, past their evidence guards.
		beforeOldSweepSchemaDrop(t, tx)
		mustExec(t, tx, evidenceGuard.ReplaceAllString(migrationBody(t, transferRefusals+".down.sql"), ""))
		mustExec(t, tx, `
			INSERT INTO treasury_custody (blockchain_id, chain_asset_id, position, source, treasury_balance)
			SELECT ?, id, 7, 'node', 5 FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
			blockchainID, blockchainID)
		// An UPDATE, as the column exists only below this version: the test INSERT audit reads today's schema.
		mustExec(t, tx, `UPDATE treasury_custody SET transfer_refused_at = '2026-09-30 12:00:00+00' WHERE blockchain_id = ?`,
			blockchainID)

		mustExec(t, tx, migrationBody(t, transferRefusals+".up.sql"))

		var moved []string
		if err := tx.Raw(`SELECT refused_at::text FROM treasury_transfer_refusals WHERE blockchain_id = ?`,
			blockchainID).Scan(&moved).Error; err != nil {
			t.Fatalf("read the moved marks: %v", err)
		}
		if len(moved) != 1 || moved[0] != "2026-09-30 12:00:00+00" {
			t.Fatalf("marks after the upgrade %q, want the one the reading held, at its time", moved)
		}
		return rolledBack
	})
	if !errors.Is(err, rolledBack) {
		t.Fatalf("the upgrade over a marked reading: %v", err)
	}
}

// prove-reversible cannot see this: its up-one drops the column again before the dump.
func TestTheRefusalMarkRollbackRestoresTheCustodyColumnAsItWasAdded(t *testing.T) {
	const statement = "ALTER TABLE public.treasury_custody ADD COLUMN transfer_refused_at timestamp with time zone;"
	added := migrationText(t, "79_a_tron_payout_settles_on_its_transfer_and_a_refused_token_pays_nothing.up.sql")
	if !strings.Contains(added, statement) {
		t.Fatalf("the column was not added as %q; compare the rollback with what was", statement)
	}
	if !strings.Contains(migrationText(t, transferRefusals+".up.sql"),
		"ALTER TABLE public.treasury_custody DROP COLUMN transfer_refused_at;") {
		t.Fatal("the upgrade no longer drops the column, so the rollback below restores nothing it removed")
	}
	if !strings.Contains(migrationText(t, transferRefusals+".down.sql"), statement) {
		t.Fatalf("the rollback does not restore the column as it was added: %q", statement)
	}
}
