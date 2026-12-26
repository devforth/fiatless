package confirmationworker_test

import (
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The scanner's last block, read while the treasury holds gap more than the ledger counts, and a person's Count of it.
func countAtTheHead(t *testing.T, db *gorm.DB, blockchainID, assetID uuid.UUID, gap string) error {
	t.Helper()
	var head struct {
		Position int64
		Hash     string `gorm:"column:block_hash"`
		Balance  string
	}
	if err := db.Raw(`
		SELECT block.position, block.block_hash,
		       ((SELECT sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END) FROM ledger_postings
		          WHERE chain_asset_id = ?) + ?::numeric)::text AS balance
		  FROM chain_blocks AS block WHERE block.blockchain_id = ? AND block.status = 'canonical'
		 ORDER BY block.position DESC LIMIT 1`, assetID, gap, blockchainID).Scan(&head).Error; err != nil {
		t.Fatal(err)
	}
	const reason = "a transfer from the exchange"
	audit := testutil.ConsoleAuditEvent(t, db, "admin_console.treasury.count", "chain_asset", assetID.String(),
		map[string]any{"network_id": blockchainID, "position": head.Position, "expected_gap": gap, "reason": reason})
	var counted error
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := treasurycustody.Record(t.Context(), runtime, treasurycustody.Reading{
			BlockchainID: blockchainID, ChainAssetID: assetID, Position: head.Position, BlockHash: head.Hash,
			Source: treasurycustody.SourceNode, TreasuryBalance: head.Balance,
		}); err != nil {
			t.Fatalf("read the treasury: %v", err)
		}
		_, counted = ops.CountTreasury(t.Context(), runtime, ops.CountRequest{
			ChainAssetID: assetID, Position: head.Position, ExpectedGap: gap, Reason: reason,
			ConsoleAuditEventID: audit, Operator: "operator:console",
		}, confirmationworker.PostingPaths())
	})
	return counted
}

// A failed payout's bytes land and pay after all, however it failed: no Count nets the payment away unseen, and once a
// person acknowledged its incident the next Count takes it in. One that stayed failed holds no Count back.
func TestACountWaitsForAFailedPayoutsPaymentToBeAcknowledged(t *testing.T) {
	t.Parallel()
	live := []string{"canonical-evm-live", "canonical-evm-confirmation"}
	landsAgain := func(t *testing.T, payout evmPayoutReinclusion, salt uint64, succeeded bool) {
		t.Helper()
		payout.reorg(t, salt)
		payout.remineAs(t, succeeded)
		if failures := payout.drain(t, 4, live...); len(failures) != 0 {
			t.Fatalf("the lanes failed on the landing: %q", failures)
		}
	}
	for _, test := range []struct {
		name string
		// Fails the payout, asks stayed once it is failed for good, then lands it paying.
		run func(t *testing.T, stayed func(*gorm.DB, uuid.UUID, uuid.UUID)) (db *gorm.DB, network, asset, payout uuid.UUID)
	}{
		{"failed by the chain", func(t *testing.T, stayed func(*gorm.DB, uuid.UUID, uuid.UUID),
		) (*gorm.DB, uuid.UUID, uuid.UUID, uuid.UUID) {
			payout := settleAnEIP1559PayoutAs(t, false)
			lane := payout.lane
			confirmationworker.SeedTreasuryWalletOf(t, lane.db, lane.transactionID, "m/44h/60h/0h/0/0")
			landsAgain(t, payout, 1, false)
			stayed(lane.db, lane.blockchainID, lane.assetID)
			landsAgain(t, payout, 2, true)
			return lane.db, lane.blockchainID, lane.assetID, lane.withdrawalID
		}},
		{"failed by an operator after it settled", func(t *testing.T, stayed func(*gorm.DB, uuid.UUID, uuid.UUID),
		) (*gorm.DB, uuid.UUID, uuid.UUID, uuid.UUID) {
			payout := settleAnEIP1559PayoutAs(t, true)
			lane := payout.lane
			confirmationworker.SeedTreasuryWalletOf(t, lane.db, lane.transactionID, "m/44h/60h/0h/0/0")
			landsAgain(t, payout, 1, false)
			if _, err := opstest.Fail(t, lane.db, lane.withdrawalID); err != nil {
				t.Fatalf("fail the payout: %v", err)
			}
			stayed(lane.db, lane.blockchainID, lane.assetID)
			landsAgain(t, payout, 2, true)
			return lane.db, lane.blockchainID, lane.assetID, lane.withdrawalID
		}},
		{"failed on a nonce another transaction took", func(t *testing.T, stayed func(*gorm.DB, uuid.UUID, uuid.UUID),
		) (*gorm.DB, uuid.UUID, uuid.UUID, uuid.UUID) {
			lane := seedConsumedNonceLane(t)
			lane.runLanes(t, 1, 2)
			if _, err := opstest.Fail(t, lane.db, lane.withdrawalID); err != nil {
				t.Fatalf("fail the payout: %v", err)
			}
			lane.nameTheTreasuryWallet(t)
			var asset uuid.UUID
			if err := lane.db.Raw(`SELECT chain_asset_id FROM withdrawals WHERE id = ?`, lane.withdrawalID).
				Row().Scan(&asset); err != nil {
				t.Fatal(err)
			}
			land := func(salt, head, status uint64) {
				lane.node.mutex.Lock()
				lane.node.head = head
				lane.node.build(18, head, lane.node.headers[17].Hash(), salt)
				lane.node.mutex.Unlock()
				lane.node.mineTreasuryTransaction(18, lane.payoutTx)
				lane.node.mutex.Lock()
				lane.node.receipt.Status = status
				lane.node.mutex.Unlock()
				drainTo(t, lane.db, lane.bundle, lane.blockchainID, int64(head)+1)
			}
			// First as a failure, which pays nobody and names nothing to acknowledge.
			land(7, 22, types.ReceiptStatusFailed)
			stayed(lane.db, lane.blockchainID, asset)
			land(8, 24, types.ReceiptStatusSuccessful)
			return lane.db, lane.blockchainID, asset, lane.withdrawalID
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			db, network, asset, payout := test.run(t, func(db *gorm.DB, network, asset uuid.UUID) {
				var named int
				if err := db.Raw(`SELECT count(*) FROM treasury_incidents WHERE kind = 'failed_payout_landed'`).
					Row().Scan(&named); err != nil || named != 0 {
					t.Fatalf("a payout that stayed failed has %d landing incidents (%v), want none", named, err)
				}
				if err := countAtTheHead(t, db, network, asset, "1"); err != nil {
					t.Fatalf("a Count while the payout stayed failed = %v, want it booked", err)
				}
			})
			if got := testutil.MerchantEndStates(t, db, "withdrawal", payout.String()); len(got) != 1 ||
				got[0] != "payout.failed/failed" {
				t.Fatalf("premise: the payout's merchant ends at %v, want it failed", got)
			}
			// 10 came from outside, 2.5 left with the payout.
			var refusal *ops.CountRefusal
			if err := countAtTheHead(t, db, network, asset, "7.5"); !errors.As(err, &refusal) ||
				refusal.Code != ops.CountNotSettled || refusal.Rule != treasurycustody.ReasonPayoutLandedAfterFailure {
				t.Fatalf("a Count over the unacknowledged payment = %v, want it refused as %s", err,
					treasurycustody.ReasonPayoutLandedAfterFailure)
			}
			// As the console's acknowledge does.
			testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
				if closed := console.Exec(`
					UPDATE treasury_incidents SET acknowledged_at = clock_timestamp(), acknowledged_by = 'owner@example.test',
					       acknowledgement_reason = 'settled with the merchant'
					 WHERE kind = 'failed_payout_landed' AND acknowledged_at IS NULL`); closed.Error != nil ||
					closed.RowsAffected != 1 {
					t.Fatalf("acknowledged %d incidents (%v), want the landing's one", closed.RowsAffected, closed.Error)
				}
			})
			if err := countAtTheHead(t, db, network, asset, "7.5"); err != nil {
				t.Fatalf("a Count once the payment is acknowledged = %v, want it booked", err)
			}
		})
	}
}

// The payment of a payout failed earlier can be the payment of an equal new one: a person confirms the new payout on it,
// its money is posted then, and nothing is left for a Count to wait for.
func TestAFailedPayoutsPaymentConfirmsAnEqualNewPayout(t *testing.T) {
	t.Parallel()
	lane := seedConsumedNonceLane(t)
	lane.runLanes(t, 1, 2)
	if _, err := opstest.Fail(t, lane.db, lane.withdrawalID); err != nil {
		t.Fatalf("fail the payout: %v", err)
	}
	lane.nameTheTreasuryWallet(t)
	lane.reorgInThePayout(t)
	var asset uuid.UUID
	if err := lane.db.Raw(`SELECT chain_asset_id FROM withdrawals WHERE id = ?`, lane.withdrawalID).
		Row().Scan(&asset); err != nil {
		t.Fatal(err)
	}
	var refusal *ops.CountRefusal
	if err := countAtTheHead(t, lane.db, lane.blockchainID, asset, "10"); !errors.As(err, &refusal) ||
		refusal.Rule != treasurycustody.ReasonPayoutLandedAfterFailure {
		t.Fatalf("a Count over the failed payout's payment = %v, want %s", err,
			treasurycustody.ReasonPayoutLandedAfterFailure)
	}
	equal := seedEVMWithdrawal(t, lane.db, lane.blockchainID, asset)
	if paid, err := opstest.PaidBy(t, lane.db, equal, lane.payoutHash); err != nil || paid.PostedEffects == 0 {
		t.Fatalf("the new payout on the old one's payment = %+v, %v; want it confirmed and posted", paid, err)
	}
	if err := countAtTheHead(t, lane.db, lane.blockchainID, asset, "10"); err != nil {
		t.Fatalf("a Count once the payment is the new payout's = %v, want it booked", err)
	}
}
