package schemarules

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Migration 211 dates each USD rate kept before it by its transaction's confirmation, a time a revert keeps; a rate
// whose confirmation a re-inclusion cleared goes, as the next confirmation keeps its own.
func TestMigration211DatesTheRatesKeptBeforeItByTheirConfirmation(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TMigrationRatesTreasuryAddress0211")
	confirmed := f.effect(t, "confirmed", "canonical", "confirmed", "balance_delta", f.walletAddress, "1")
	reverted := f.effect(t, "reverted", "orphaned", "provisional", "balance_delta", f.walletAddress, "2")
	mustExec(t, f.db, `UPDATE chain_transactions SET confirmed_at = reverted_at WHERE id = ?`, reverted.transactionID)
	redetected := f.effect(t, "detected", "canonical", "provisional", "balance_delta", f.walletAddress, "3")
	for _, kept := range []seededEffect{confirmed, reverted, redetected} {
		mustExec(t, f.db, `INSERT INTO transaction_usd_rates (chain_transaction_id, chain_asset_id, usd_rate, rated_at)
			VALUES (?, ?, 2, '2000-01-01Z')`, kept.transactionID, f.assetID)
	}

	body := func(suffix string) string {
		raw, err := os.ReadFile(filepath.Join("..", "..", "migrations",
			"211_a_coin_keeps_its_daily_close_and_a_usd_rate_when_it_was_taken."+suffix))
		if err != nil {
			t.Fatal(err)
		}
		return strings.TrimSuffix(strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(string(raw)), "BEGIN;")), "COMMIT;")
	}
	down := body("down.sql")
	// Its evidence block refuses a database that holds rows; the schema it takes back follows it.
	_, schema, found := strings.CutLast(down, "$evidence$;")
	if !found {
		t.Fatal("migration 211's down has no evidence block")
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(schema).Error; err != nil {
			return err
		}
		return tx.Exec(body("up.sql")).Error
	}); err != nil {
		t.Fatalf("migration 211 taken back and applied again over kept rates: %v", err)
	}

	var rows []struct {
		ID                uuid.UUID `gorm:"column:chain_transaction_id"`
		AtItsConfirmation bool      `gorm:"column:at_its_confirmation"`
	}
	if err := f.db.Raw(`
		SELECT kept.chain_transaction_id, kept.rated_at = confirmed.confirmed_at AS at_its_confirmation
		  FROM transaction_usd_rates AS kept
		  JOIN chain_transactions AS confirmed ON confirmed.id = kept.chain_transaction_id`).Scan(&rows).Error; err != nil {
		t.Fatal(err)
	}
	want := map[uuid.UUID]string{confirmed.transactionID: "confirmed", reverted.transactionID: "reverted"}
	if len(rows) != len(want) {
		t.Errorf("rates kept = %+v, want the confirmed and the reverted transaction's, not the re-detected one's", rows)
	}
	for _, row := range rows {
		if want[row.ID] == "" || !row.AtItsConfirmation {
			t.Errorf("kept rate %+v: want one of %v, dated at its confirmation", row, want)
		}
	}
}
