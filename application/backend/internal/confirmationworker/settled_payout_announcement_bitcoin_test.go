package confirmationworker_test

import (
	"strconv"
	"testing"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/confirmationworker"
	"fiatless/internal/testutil"

	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
)

// Bitcoin's payout lane links a payout as its coins' spend settles, after its transaction confirmed.
func bitcoinSettlingLane(t *testing.T) confirmationworker.SettlingPayoutLane {
	t.Helper()
	payout := seedBitcoinPayout(t)
	db := payout.db
	// Past the treasury coin's own block, as a spend lands.
	confirmationworker.MustExec(t, db, `
		UPDATE chain_sync_checkpoints SET next_position = ? WHERE blockchain_id = ?`,
		bitcoinSpendPosition, payout.blockchainID)
	return confirmationworker.SettlingPayoutLane{
		DB: db, Stream: "live:bitcoin:canonical:v1",
		BlockchainID: payout.blockchainID, AssetID: payout.assetID, WithdrawalID: payout.withdrawalID,
		Treasury: payout.treasury, AddressType: "p2tr",
		Send: func(t *testing.T) (string, string, string) {
			t.Helper()
			sent := payout.send(t)
			fee := strconv.FormatInt(sent.FeeSat, 10)
			return sent.TxID, fee + "e-8", fee
		},
		// The treasury coin it spends, then the payout's output, as the decoder records them.
		Record: func(t *testing.T, transactionID uuid.UUID) {
			t.Helper()
			confirmationworker.MustExec(t, db, `
				WITH spend AS (
				    INSERT INTO chain_events (
				        id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
				        event_kind, source, status, finality, allowlist_revision, event_time)
				    SELECT gen_random_uuid(), blockchain_id, inclusion_block_id, inclusion_position, inclusion_block_hash,
				           id, tx_hash, tx_hash, 'bitcoin_transfer', 'node', 'canonical', 'provisional', 1, now()
				      FROM chain_transactions WHERE id = ?
				    RETURNING id, blockchain_id)
				INSERT INTO chain_effects (
				    id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
				SELECT gen_random_uuid(), spend.blockchain_id, spend.id, ?, 0, ?, ?, -0.005, '-0.005', 'balance_delta'
				  FROM spend`, transactionID, "in:0x"+bitcoinNonPalindromicTxID+":0", payout.assetID, payout.treasury)
			testutil.RecordPayoutTransfer(t, db, transactionID)
		},
		// The coin ingester marks the coins spent by the confirmed transaction; settlement keys on them.
		Settle: func(t *testing.T) {
			t.Helper()
			ingester, err := bitcoinutxo.NewIngester(
				db, payout.blockchainID, &chaincfg.SigNetParams, bitcoinutxo.IngestConfig{})
			if err != nil {
				t.Fatalf("build the Bitcoin coin ingester: %v", err)
			}
			if _, err := ingester.RunOnce(t.Context()); err != nil {
				t.Fatalf("ingest the Bitcoin spend: %v", err)
			}
			if err := payout.store.SettleNext(t.Context(), "bitcoin-settler"); err != nil {
				t.Fatalf("settle the Bitcoin withdrawal: %v", err)
			}
		},
	}
}

func TestABitcoinPayoutIsAnnouncedOnceItSettles(t *testing.T) {
	t.Parallel()
	for _, customer := range []bool{true, false} {
		t.Run(map[bool]string{true: "customer address", false: "outside address"}[customer], func(t *testing.T) {
			confirmationworker.AssertAPayoutIsAnnouncedOnceItSettles(t, bitcoinSettlingLane(t), customer)
		})
	}
}

// Bitcoin rewinds only below its confirmation count, so its payout reverts while detected.
func TestARevertedBitcoinPayoutIsAnnouncedOnceItSettles(t *testing.T) {
	t.Parallel()
	for _, customer := range []bool{true, false} {
		t.Run(map[bool]string{true: "customer address", false: "outside address"}[customer], func(t *testing.T) {
			confirmationworker.AssertARevertedPayoutIsAnnouncedOnceItSettles(t, bitcoinSettlingLane(t), customer, false)
		})
	}
}
