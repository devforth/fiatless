package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A Tron node that fails its next reference-block reads, as a TronGrid 503 or a gRPC deadline does.
type flakyReferenceTronNode struct {
	*tronLedgerNode
	failures int
}

func (n *flakyReferenceTronNode) ReferenceBlockAtHead(ctx context.Context) (tronoutbound.ReferenceBlock, error) {
	if n.failures > 0 {
		n.failures--
		return tronoutbound.ReferenceBlock{}, &TronSweepRPCError{Cause: errors.New("rpc error: code = Unavailable")}
	}
	return n.tronLedgerNode.ReferenceBlockAtHead(ctx)
}

// The fixture's lane with a lease a test can wait out; production holds a claim for two minutes.
func shortLeaseTronWorker(t *testing.T, f *tronTRC20SweepFixture, db *gorm.DB) *TronSweepWorker {
	t.Helper()
	store, err := NewStore(db, f.store.policies)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := NewTronExecutionStore(db, f.executions.policies, f.executions.tronResolver)
	if err != nil {
		t.Fatal(err)
	}
	worker, err := NewTronSweepWorker(store, executions, f.worker.observation, f.worker.planning, f.broadcaster,
		TronSweepWorkerConfig{
			Owner: tronSweepFixtureOwner, LeaseDuration: 15 * time.Second, PlanningPageSize: 50,
			NodeTimeout: 5 * time.Second, BroadcastTimeout: 5 * time.Second,
		})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

// Lapses the network's live leg leases as waiting them out would: both ends move back, so each keeps its length.
func waitOutTheLegLease(t *testing.T, c *consolidationCore) {
	t.Helper()
	testutil.WithTriggersDisabled(t, c.db, "evm_sweep_leg_executions", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE evm_sweep_leg_executions
			   SET lease_acquired_at = lease_acquired_at - (lease_expires_at - clock_timestamp())
			                           - interval '50 milliseconds',
			       lease_expires_at = clock_timestamp() - interval '50 milliseconds'
			 WHERE blockchain_id = ? AND lease_expires_at > clock_timestamp() - interval '50 milliseconds'`,
			c.blockchainID)
	})
}

// Ages the reserved plan's quote and observation as a production lease would.
func ageTronPlanEvidence(t *testing.T, c *consolidationCore, by time.Duration) {
	t.Helper()
	interval := fmt.Sprintf("%d microseconds", by.Microseconds())
	testutil.WithTriggersDisabled(t, c.db, "evm_sweep_erc20_plans", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE evm_sweep_erc20_plans
			SET fee_quote_started_at = fee_quote_started_at - ?::interval, planned_at = planned_at - ?::interval
			WHERE blockchain_id = ?`, interval, interval, c.blockchainID)
	})
	testutil.WithTriggersDisabled(t, c.db, "evm_sweep_erc20_balance_observations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE evm_sweep_erc20_balance_observations
			SET observed_at = observed_at - ?::interval WHERE blockchain_id = ?`, interval, c.blockchainID)
	})
}

func (f *tronTRC20SweepFixture) treasuryLaneRows(t *testing.T) int64 {
	t.Helper()
	return f.scalar(t, `SELECT count(*) FROM active_evm_address_lanes WHERE blockchain_id = ? AND address = ?`,
		f.blockchainID, f.treasury.Address())
}

// One failed reference read must not strand the top-up: the next claim observes the wallet again and signs,
// although the plan's quote and observation went stale while the lease ran out.
func TestATronTopUpThatMissedItsClaimSignsOnTheNextOne(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	worker := shortLeaseTronWorker(t, f, f.db)
	worker.planning.node = &flakyReferenceTronNode{tronLedgerNode: f.node, failures: 1}
	ctx := context.Background()

	if err := worker.ProcessNext(ctx); err == nil {
		t.Fatal("the claim whose reference read failed reported success")
	}
	if signed := f.signedIntents(t, "gas_top_up"); signed != 0 {
		t.Fatalf("the missed claim signed %d top-ups", signed)
	}
	waitOutTheLegLease(t, f.consolidationCore)
	ageTronPlanEvidence(t, f.consolidationCore, 3*time.Minute)
	f.advanceHead(t)

	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("the next claim after the miss: %v", err)
	}
	if signed := f.signedIntents(t, "gas_top_up"); signed != 1 {
		t.Fatalf("the next claim signed %d top-ups, want the one", signed)
	}
	requireLeg(t, f.consolidationCore, "broadcast", "active")
}

// No failure at all: the first claim comes after the quote's 15 s and still signs.
func TestATronTopUpClaimedSixteenSecondsAfterItsReservationSigns(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	ageTronPlanEvidence(t, f.consolidationCore, 16*time.Second)

	if err := f.worker.ProcessNext(context.Background()); err != nil {
		t.Fatalf("a healthy claim 16 s after the reservation: %v", err)
	}
	if signed := f.signedIntents(t, "gas_top_up"); signed != 1 {
		t.Fatalf("the late first claim signed %d top-ups, want the one", signed)
	}
}

// A top-up that misses its claim twice gives the treasury back at once rather than holding it another lease; nothing
// was signed, so the next session plans the wallet again.
func TestATronTopUpThatMissesTwiceGivesTheTreasuryBackAtOnce(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	other := tokenOnlyWallet(t, f, 7)
	f.reserve(t)
	ctx := context.Background()
	reserved := f.text(t, `SELECT deposit_wallet_id::text FROM evm_sweep_items WHERE blockchain_id = ? AND status = 'reserved'`,
		f.blockchainID)
	waiting := f.depositID
	if reserved == f.depositID.String() {
		waiting = other
	}

	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := shortLeaseTronWorker(t, f, runtime)
		worker.planning.node = &flakyReferenceTronNode{tronLedgerNode: f.node, failures: 2}
		if err := worker.ProcessNext(ctx); err == nil {
			t.Fatal("the first missed claim reported success")
		}
		if rows := f.treasuryLaneRows(t); rows != 1 {
			t.Fatalf("after one miss the treasury lane has %d rows; the plan still holds it for one lease", rows)
		}
		waitOutTheLegLease(t, f.consolidationCore)
		if err := worker.ProcessNext(ctx); err == nil {
			t.Fatal("the second missed claim reported success")
		}
	})

	if rows := f.treasuryLaneRows(t); rows != 0 {
		t.Fatalf("after the second miss the treasury lane still has %d rows", rows)
	}
	if got := f.text(t, `
		SELECT execution.attention_reason_code || '/' || item.skip_reason_code || '/' || reservation.release_reason_code
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_items AS item ON item.id = execution.evm_sweep_item_id
		  JOIN evm_sweep_fee_reservations AS reservation ON reservation.id = execution.fee_reservation_id
		 WHERE execution.blockchain_id = ? AND execution.status = 'operator_attention'`, f.blockchainID); got !=
		"plan_expired_unsigned/plan_expired_unsigned/plan_expired_unsigned" {
		t.Fatalf("the ended plan reads %q", got)
	}
	if signed := f.signedIntents(t, "gas_top_up"); signed != 0 {
		t.Fatalf("an ended plan signed %d top-ups", signed)
	}
	if rows := f.scalar(t, `SELECT count(*) FROM lane_item_quarantine`); rows != 0 {
		t.Fatalf("the misses counted toward setting a wallet aside: %d rows", rows)
	}
	// The other invoice's two-leg plan takes the treasury the moment it is free.
	if err := f.worker.ReserveNext(ctx); err != nil {
		t.Fatalf("reserve the waiting invoice: %v", err)
	}
	if got := f.text(t, `SELECT status FROM evm_sweep_items WHERE deposit_wallet_id = ? AND chain_asset_id = ?`,
		waiting, f.tokenAsset); got != "reserved" {
		t.Fatalf("the waiting invoice is %s once the treasury is free, want reserved", got)
	}
}

// Fresh evidence that no longer holds the plan's money ends the plan on its first claim: the token it would sweep
// left the wallet (a reorged deposit), so the next session plans what is there.
func TestATronPlanItsWalletNoLongerFundsEndsOnItsFirstClaim(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	f.advanceHead(t)
	f.creditDeposit(t, f.tokenAsset, "-60")
	f.node.token[f.deposit.Address()] = big.NewInt(40_000_000)

	err := f.worker.ProcessNext(context.Background())
	if !errors.Is(err, ErrStalePlanEvidence) {
		t.Fatalf("a plan its wallet no longer funds returned %v, want %v", err, ErrStalePlanEvidence)
	}
	if signed := f.signedIntents(t, "gas_top_up"); signed != 0 {
		t.Fatalf("the unfunded plan signed %d top-ups", signed)
	}
	requireLeg(t, f.consolidationCore, "operator_attention", "released")
	if rows := f.treasuryLaneRows(t); rows != 0 {
		t.Fatalf("the ended plan still holds the treasury lane: %d rows", rows)
	}
}

// Once bytes of a leg exist its plan never ends this way: the lane leaves it, and the schema refuses the skip.
func TestASignedLegsPlanIsNeverEndedAsUnsigned(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	ctx := context.Background()
	lease, err := f.executions.ClaimPreparation(ctx, tronSweepFixtureOwner, 2*time.Minute,
		[]uuid.UUID{f.blockchainID})
	if err != nil || lease == nil {
		t.Fatalf("claim the top-up: lease=%v err=%v", lease, err)
	}
	attempt, err := f.executions.PrepareTronSignedAttempt(ctx, *lease, f.worker.planning)
	if err != nil {
		t.Fatalf("sign the top-up: %v", err)
	}

	if err := f.executions.ReleaseUnsignedPlan(ctx, *lease); err != nil {
		t.Fatalf("releasing a signed leg's plan returned %v, want a no-op", err)
	}
	requireLeg(t, f.consolidationCore, "signing", "active")

	// Sent and accepted; then the exit's three writes at once, as a careless writer would make them.
	if err := f.executions.BroadcastInitial(ctx, *attempt, 2*time.Minute, 15*time.Second,
		func(context.Context, []byte) (string, error) { return attempt.TxHash, nil }); err != nil {
		t.Fatalf("send the top-up: %v", err)
	}
	requireLeg(t, f.consolidationCore, "broadcast", "active")
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		err := runtime.Transaction(func(tx *gorm.DB) error {
			for _, statement := range []string{`
				UPDATE evm_sweep_leg_executions
				   SET status = 'operator_attention', attention_reason_code = 'plan_expired_unsigned',
				       attention_requested_at = clock_timestamp(), lease_owner = NULL, lease_acquired_at = NULL,
				       lease_expires_at = NULL, updated_at = clock_timestamp()
				 WHERE evm_sweep_item_id = ?`, `
				UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = 'plan_expired_unsigned',
				       updated_at = clock_timestamp()
				 WHERE id = ?`, `
				UPDATE evm_sweep_fee_reservations
				   SET status = 'released', release_reason_code = 'plan_expired_unsigned', released_by = 'test',
				       terminal_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE evm_sweep_item_id = ?`,
			} {
				if err := tx.Exec(statement, lease.ItemID).Error; err != nil {
					return err
				}
			}
			return nil
		})
		testutil.RequireRefusal(t, err, "55000", "may only be skipped once", "end a sent leg's plan as unsigned")
	})
	if got := f.text(t, `SELECT status FROM evm_sweep_fee_reservations WHERE evm_sweep_item_id = ?`, lease.ItemID); got != "active" {
		t.Fatalf("the sent leg's hold is %s, want active", got)
	}
}

// A claim that outlived its lease ends nothing: the leg is another claim's now.
func TestAReclaimedLegsPlanIsNotEndedByTheClaimItReplaced(t *testing.T) {
	t.Parallel()
	f := newTronTRC20SweepFixture(t)
	f.reserve(t)
	ctx := context.Background()
	networks := []uuid.UUID{f.blockchainID}
	first, err := f.executions.ClaimPreparation(ctx, tronSweepFixtureOwner, 2*time.Second, networks)
	if err != nil || first == nil {
		t.Fatalf("first claim: lease=%v err=%v", first, err)
	}
	waitOutTheLegLease(t, f.consolidationCore)
	second, err := f.executions.ClaimPreparation(ctx, tronSweepFixtureOwner, 2*time.Minute, networks)
	if err != nil || second == nil || second.ExecutionID != first.ExecutionID {
		t.Fatalf("reclaim: lease=%v err=%v", second, err)
	}

	if err := f.executions.ReleaseUnsignedPlan(ctx, *first); err != nil {
		t.Fatalf("the replaced claim's release returned %v, want a no-op", err)
	}
	requireLeg(t, f.consolidationCore, "signing", "active")
	if err := f.executions.ReleaseUnsignedPlan(ctx, *second); err != nil {
		t.Fatalf("the live claim's release: %v", err)
	}
	requireLeg(t, f.consolidationCore, "operator_attention", "released")
}
