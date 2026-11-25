package evmsweep

import (
	"math/big"
	"testing"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The leg landed at block 42 with the treasury's credit, and nothing linked yet.
func (f *tronSweepFixture) landedLeg(t *testing.T) {
	t.Helper()
	hash := f.sweepToBroadcast(t)
	blockID, txID, blockHash := f.writeOutcome(t, hash, 0, true)
	eventID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
			event_kind, source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'tron_transfer', 'node', 'canonical', 'finalized', 1, now())`,
		eventID, f.blockchainID, blockID, blockHash, txID, "tron:"+hash+":transfer", hash)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, 'to:treasury', 0, ?, ?, 9.9, '9900000', 'balance_delta')`,
		uuid.New(), f.blockchainID, eventID, f.nativeAsset, f.treasury.Address())
	testutil.MustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100 WHERE blockchain_id = ?`,
		f.blockchainID)
}

func (f *tronSweepFixture) custodyReason(t *testing.T) string {
	t.Helper()
	var evaluation treasurycustody.Evaluation
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		var err error
		evaluation, err = treasurycustody.Evaluate(
			tx, confirmationworker.PostingPaths(), f.blockchainID, f.nativeAsset, 50, "")
		return err
	}); err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	return evaluation.Reason
}

// A sweep's reserved fee is held back from the treasury's payable, as the Tron payout gate holds it back.
func TestThePayableHoldsBackASweepsReservedFee(t *testing.T) {
	t.Parallel()
	f := newTronSweepFixture(t)
	f.sweepToReservation(t)
	reserved := decimal.RequireFromString(f.text(t, `
		SELECT sum(amount)::text FROM evm_sweep_fee_reservations WHERE blockchain_id = ? AND status = 'active'`,
		f.blockchainID))
	if !reserved.IsPositive() {
		t.Fatalf("reserved = %s, want the sweep's fee held", reserved)
	}
	if err := treasurycustody.Record(t.Context(), f.db, treasurycustody.Reading{
		BlockchainID: f.blockchainID, ChainAssetID: f.nativeAsset, Position: 1,
		Source: treasurycustody.SourceNode, TreasuryBalance: "15",
	}); err != nil {
		t.Fatal(err)
	}
	networks, err := treasurycustody.Overview(t.Context(), f.db, map[uuid.UUID]treasurycustody.PayoutCeiling{
		f.blockchainID: {Fee: big.NewInt(1_000_000), TokenFee: big.NewInt(1_000_000), LedgerFee: big.NewInt(1_000_000)},
	})
	if err != nil {
		t.Fatal(err)
	}
	want := decimal.RequireFromString("14").Sub(reserved).String()
	for _, network := range networks {
		for _, asset := range network.Assets {
			if asset.AssetID != f.nativeAsset {
				continue
			}
			if asset.Payable != want {
				t.Fatalf("payable = %s, want 15 less the %s reserved and the 1 TRX fee", asset.Payable, reserved)
			}
			return
		}
	}
	t.Fatal("the overview does not list the native asset")
}

// A sweep leg that landed posts once its lane links it: until then a Count waits, and a leg that needs a person
// names itself, because nothing would post the treasury's credit.
func TestALandedSweepLegBlocksTheCountAndNamesItself(t *testing.T) {
	t.Parallel()
	t.Run("unlinked, then linked and unposted", func(t *testing.T) {
		f := newTronSweepFixture(t)
		f.landedLeg(t)
		if got := f.custodyReason(t); got != treasurycustody.ReasonSweepUnlinked {
			t.Fatalf("reason = %q with the leg landed and unlinked, want %q", got, treasurycustody.ReasonSweepUnlinked)
		}
		f.settle(t)
		if got := f.custodyReason(t); got != treasurycustody.ReasonMovementUnposted {
			t.Fatalf("reason = %q with the leg linked and its credit unposted, want %q",
				got, treasurycustody.ReasonMovementUnposted)
		}
	})
	t.Run("the leg needs a person", func(t *testing.T) {
		f := newTronSweepFixture(t)
		f.landedLeg(t)
		testutil.MustExec(t, f.db, `
			UPDATE evm_sweep_leg_executions
			   SET status = 'operator_attention', attention_reason_code = 'sweep_leg_landed_unrecognised',
			       attention_requested_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE blockchain_id = ? AND status = 'broadcast'`, f.blockchainID)
		if got := f.custodyReason(t); got != treasurycustody.ReasonSweepInReconciliation {
			t.Fatalf("reason = %q with the leg waiting on a person, want %q",
				got, treasurycustody.ReasonSweepInReconciliation)
		}
	})
}
