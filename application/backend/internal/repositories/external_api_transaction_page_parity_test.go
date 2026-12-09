package repositories_test

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The filter is <> 'fee', not = 'balance_delta': Bitcoin has other kinds an allowlist would drop.
func TestExternalAPIFeeEffectOnADepositWalletIsNotMovement(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedOutboundAssetFixture(t, db)
	store := repositoriestest.NewExternalStore(t, db, fixture.BlockchainID)
	policyID, policyVersion := seedAmountsConfirmationPolicy(t, db, fixture.BlockchainID)
	walletID := seedActiveDepositWallet(
		t, db, fixture.BlockchainID, "0x2222222222222222222222222222222222222222")

	transactionID := seedAmountsTransaction(
		t, db, fixture.BlockchainID, policyID, policyVersion, "0xfeekind")
	seedTransactionRole(t, db, fixture.BlockchainID, transactionID, "deposit")
	seedAmountsEffect(t, db, fixture.BlockchainID, transactionID, walletID,
		fixture.TokenAssetID, "fee-transfer", "40")
	seedAmountsEffectOfKind(t, db, fixture.BlockchainID, transactionID, walletID,
		fixture.TokenAssetID, "fee-charge", "-3", models.ChainEffectKindFee)

	record, err := store.GetTransaction(t.Context(), transactionID)
	if err != nil {
		t.Fatalf("get transaction: %v", err)
	}
	if len(record.Amounts) != 1 || record.Amounts[0].Amount.String() != "40" {
		t.Fatalf("amounts = %#v, want a single 40 credit — the fee effect on the "+
			"ledger's own wallet is reported as `fee`, never as movement",
			record.Amounts)
	}
}

// Tests run as the schema owner, so only this catches a table the runtime role cannot SELECT.
func TestExternalAPIAmountsTablesAreReadableByTheRuntimeRole(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	for _, table := range []string{
		"chain_effects", "chain_events", "deposit_wallets", "withdrawals",
		"chain_transactions", "bitcoin_sweep_transaction_links",
	} {
		var readable bool
		if err := db.Raw(
			`SELECT has_table_privilege('fiatless_runtime', ?, 'SELECT')`, table,
		).Scan(&readable).Error; err != nil {
			t.Fatalf("ask the catalog about %s: %v", table, err)
		}
		if !readable {
			t.Errorf("fiatless_runtime cannot SELECT %s, which the transaction "+
				"amounts query joins", table)
		}
	}
}
