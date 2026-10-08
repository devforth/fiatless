package server

import (
	"testing"

	"fiatless/internal/testutil"
)

// The drift gauge names the out-of-band pending nonce while the payout lane keeps reading it, and goes once it is stale.
func TestTheTreasuryNonceDriftGaugeNamesTheOutsideNonceWhileItIsFresh(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()
	db, n := evmMoneyNetwork(t)
	series := `fiatless_evm_treasury_nonce_drift{network_id="` + n.blockchainID.String() + `"}`
	requireNoGauge(t, renderAsRuntime(t, db, nil), series)

	testutil.MustExec(t, db, `INSERT INTO evm_treasury_nonce_drifts (blockchain_id, address, pending_nonce, next_nonce)
		VALUES (?, ?, 42, 40)`, n.blockchainID, moneyTreasury)
	requireGauge(t, renderAsRuntime(t, db, nil), series, 42, 0)

	testutil.MustExec(t, db, `UPDATE evm_treasury_nonce_drifts SET observed_at = clock_timestamp() - interval '16 minutes'
		WHERE blockchain_id = ?`, n.blockchainID)
	requireNoGauge(t, renderAsRuntime(t, db, nil), series)
}

// An unacknowledged failed-payout landing is counted by kind; acknowledging it clears the count.
func TestTheIncidentGaugeCountsUnacknowledgedFailedPayoutLandings(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()
	db, n := evmMoneyNetwork(t)
	transactionID := n.transaction(t, n.hash(), "confirmed", true, 0)
	walletID := n.depositWallet(t).walletID
	testutil.MustExec(t, db, `INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id,
		chain_asset_id, amount, kind) VALUES (?, ?, ?, ?, -2.5, 'failed_payout_landed')`,
		n.blockchainID, transactionID, walletID, n.assetID)
	series := `fiatless_treasury_incidents_unacknowledged{kind="failed_payout_landed"}`
	requireGauge(t, renderAsRuntime(t, db, nil), series, 1, 0)
	testutil.MustExec(t, db, `UPDATE treasury_incidents SET acknowledged_at = clock_timestamp(),
		acknowledged_by = 'owner@example.test', acknowledgement_reason = 'settled with the merchant'`)
	requireNoGauge(t, renderAsRuntime(t, db, nil), series)
}
