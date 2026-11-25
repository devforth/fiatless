package evmsweep

import (
	"context"
	"fmt"
	"math/big"
	"strings"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A queued SOL payout holding sol of the treasury's lamports; returns the hold.
func (f *solanaSweepFixture) holdForAPayout(t *testing.T, sol string) uuid.UUID {
	t.Helper()
	withdrawalID, holdID := uuid.New(), uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount,
			destination_type, destination_address, fee_policy, status, requested_by
		) VALUES (?, ?, ?, 1, 'treasury', ?::numeric, ?, 'address', ?, 'normal', 'queued', 'fee-payer-test')`,
		withdrawalID, f.blockchainID, f.nativeAsset, sol, sol, newSolanaSweepKey(t).address)
	// The lane's insert guard wants a live signing lease; the hold is what matters here.
	testutil.WithTriggersDisabled(t, f.db, "withdrawal_reservations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawal_reservations (
				id, withdrawal_id, project_asset_account_id, blockchain_id, chain_asset_id, purpose, generation,
				amount, raw_amount, status, withdrawal_fencing_token, reservation_token, reserved_by,
				created_at, updated_at
			) VALUES (?, ?, ?, ?, ?, 'principal', 1, ?::numeric, ?, 'active', 1, gen_random_uuid(),
				'fee-payer-test', now(), now())`,
			holdID, withdrawalID, f.accountID, f.blockchainID, f.nativeAsset, sol, sol)
	})
	return holdID
}

func (f *solanaSweepFixture) releaseForAPayout(t *testing.T, holdID uuid.UUID) {
	t.Helper()
	testutil.MustExec(t, f.db, `
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = 'payout_failed', released_by = 'fee-payer-test',
		       terminal_at = now(), updated_at = now()
		 WHERE id = ?`, holdID)
}

// Round 22b SOLANA-AF0: a SOL payout in flight holds lamports the treasury pays it from; the fee payer gate counts
// them as the payout gate counts the sweeps' holds, or a consolidation signs against lamports already spoken for.
func TestASolanaSweepWaitsForTheSOLPayoutsInFlightHold(t *testing.T) {
	f := newSolanaSweepFixture(t, models.AssetStandardNative, true)
	f.node.lamports[f.deposit.address] = big.NewInt(10_000_000_000)
	cluster := &agaveCluster{lamports: map[string]uint64{f.deposit.address: 10_000_000_000}}
	const spare, payout = uint64(1_000_000), uint64(2_000_000)
	f.fundTreasury(cluster, solanaRentFloor+solanaConsolidationFee+spare)
	holdID := f.holdForAPayout(t, "0.002")

	logs := captureSolanaLaneLog(t)
	f.asRuntimeLane(t, cluster, func() {
		f.lanePass(t)
		f.requireSweepUntouched(t, "while a payout holds the lamports above the fee", cluster)
		if shortfall := fmt.Sprintf("shortfall=%d", payout-spare); !strings.Contains(logs.String(), shortfall) {
			t.Fatalf("the wait does not name the %s the payout holds:\n%s", shortfall, logs.String())
		}
	})
	f.releaseForAPayout(t, holdID)
	f.asRuntimeLane(t, cluster, func() { f.lanePass(t) })
	if cluster.sent != 1 || len(cluster.refused) != 0 || cluster.lamports[f.deposit.address] != 0 {
		t.Fatalf("once the payout's hold is gone: %d sends, refusals %q, deposit %d lamports; want the 10 SOL swept",
			cluster.sent, cluster.refused, cluster.lamports[f.deposit.address])
	}
}

// Round 24 SOLATA notDone: the gate read the holds outside the native account lock a payout writes its holds under,
// so a payout holding SOL between that read and the reservation was counted by neither. The reservation counts again
// under the lock: the sweep waits that pass, unheld and uncharged, and reserves once the payout's hold is gone.
func TestASolanaSweepCountsAPayoutHoldTakenAfterItsGateRead(t *testing.T) {
	t.Parallel()
	for _, standard := range []models.AssetStandard{models.AssetStandardNative, models.AssetStandardSolanaSPL} {
		t.Run(string(standard), func(t *testing.T) {
			f := newSolanaSweepFixture(t, standard, true)
			f.fundTreasury(nil, solanaRentFloor+solanaConsolidationFee+1_000_000)
			var holdID uuid.UUID
			// 5,000 lamports past the room: less than the fee and the floor, so the room must net both out.
			f.node.onTreasury = func() { holdID = f.holdForAPayout(t, "0.001005") }
			state := func() string {
				return f.text(t, `
					SELECT item.status || '/' || item.attempt_count || '/' ||
					       (SELECT count(*) FROM evm_sweep_fee_reservations AS hold
					         WHERE hold.evm_sweep_item_id = item.id AND hold.status = 'active')
					  FROM evm_sweep_items AS item
					 WHERE item.blockchain_id = ? AND item.chain_asset_id = ?`, f.blockchainID, f.sweptAsset)
			}
			f.lanePass(t)
			if holdID == uuid.Nil {
				t.Fatal("premise: the payout's hold was never taken")
			}
			if got := state(); got != "queued/0/0" {
				t.Fatalf("after a payout held the room past the gate: item %s, want queued/0/0", got)
			}
			f.releaseForAPayout(t, holdID)
			if err := f.worker.ReserveNext(context.Background()); err != nil {
				t.Fatalf("reserve: %v", err)
			}
			if got := state(); got != "reserved/0/1" {
				t.Fatalf("once the payout's hold is gone: item %s, want reserved/0/1", got)
			}
		})
	}
}
