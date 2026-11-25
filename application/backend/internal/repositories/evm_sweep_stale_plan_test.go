package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type rateLimited struct{}

func (rateLimited) Error() string { return "429 Too Many Requests" }

// Serves the EVM worker's reads: headers that hash to the stored blocks, the wallet's balances and the treasury nonce.
type claimNode struct {
	*recoveryNode
	headers map[int64]*types.Header
	head    *types.Header
	native  *big.Int
	token   *big.Int
}

func (node *claimNode) HeaderByNumber(_ context.Context, number *big.Int) (*types.Header, error) {
	if node.headErr != nil {
		return nil, node.headErr
	}
	if number == nil {
		return node.head, nil
	}
	return node.headers[number.Int64()], nil
}

func (node *claimNode) BalanceAtCanonicalHash(context.Context, common.Address, common.Hash) (*big.Int, error) {
	return new(big.Int).Set(node.native), nil
}

func (node *claimNode) ERC20BalanceAtCanonicalHash(
	context.Context, common.Address, common.Address, common.Hash,
) (*big.Int, error) {
	return new(big.Int).Set(node.token), nil
}

// Appends a canonical block whose stored hash is its header's own and makes it the reference, as the scanner would.
func (node *claimNode) advance(t *testing.T, fixture twoLegSigningFixture, delta int64, at time.Time) {
	t.Helper()
	position := fixture.block.Position + delta
	header := &types.Header{
		Number: big.NewInt(position), Time: uint64(at.Unix()), Difficulty: big.NewInt(0),
		Extra: []byte(fmt.Sprintf("stale-plan-%d", position)),
	}
	appendTimedBlock(t, fixture, position, strings.ToLower(header.Hash().Hex()), at)
	node.headers[position] = header
	node.head = &types.Header{Number: big.NewInt(position + 5), Time: uint64(at.Unix())}
}

func appendTimedBlock(t *testing.T, fixture twoLegSigningFixture, position int64, hash string, at time.Time) {
	t.Helper()
	now := databaseClock(t, fixture.db)
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID, Position: position,
		BlockHash: &hash, ParentHash: fixture.block.BlockHash, BlockTime: &at,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityConfirmed,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	if err := fixture.db.Omit(clause.Associations).Create(&block).Error; err != nil {
		t.Fatalf("append block %d: %v", position, err)
	}
	if err := fixture.db.Model(&models.ChainSyncCheckpoint{}).Where("id = ?", fixture.checkpoint.ID).
		Updates(map[string]any{
			"version": gorm.Expr("version + 1"), "next_position": position + 1,
			"last_block_id": block.ID, "last_block_hash": hash,
			"observed_position": position, "observed_hash": hash,
			"node_heads_observed_at": now, "last_successful_scan_at": now, "updated_at": now,
		}).Error; err != nil {
		t.Fatalf("advance the checkpoint to %d: %v", position, err)
	}
}

func timeTheFixtureBlock(t *testing.T, fixture twoLegSigningFixture, at time.Time) {
	t.Helper()
	testutil.WithTriggersDisabled(t, fixture.db, "chain_blocks", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE chain_blocks SET block_time = ? WHERE id = ?`, at, fixture.block.ID)
	})
}

// The fixture's two-leg plan as a worker lane with a lease a test can wait out.
func claimWorker(t *testing.T, fixture twoLegSigningFixture, db *gorm.DB, node *claimNode) *evmsweep.SweepWorker {
	t.Helper()
	asset := fixture.asset
	policies := sweepPolicySet(t, asset)
	planning, err := evmsweep.NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := evmsweep.NewExecutionStore(db, policies, fixture.resolver)
	if err != nil {
		t.Fatal(err)
	}
	feePolicy := testSweepFeePolicy()
	nativeObservation, err := evmsweep.NewNativeObservationNetwork(
		asset.BlockchainID, recoveryChainID, preparationProviderID, node)
	if err != nil {
		t.Fatal(err)
	}
	erc20Observation, err := evmsweep.NewERC20ObservationNetwork(
		asset.BlockchainID, recoveryChainID, preparationProviderID, node)
	if err != nil {
		t.Fatal(err)
	}
	nativePlanning, err := evmsweep.NewNativePlanningNetwork(
		asset.BlockchainID, recoveryChainID, preparationProviderID, node, feePolicy, models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatal(err)
	}
	erc20Planning, err := evmsweep.NewERC20PlanningNetwork(
		asset.BlockchainID, recoveryChainID, preparationProviderID, node, feePolicy, models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatal(err)
	}
	network, err := evmsweep.NewSweepWorkerNetwork(asset.BlockchainID, recoveryChainID, preparationProviderID, node,
		evmsweep.SweepPlanningViews{
			NativeObservation: nativeObservation, ERC20Observation: erc20Observation,
			NativePlanning: nativePlanning, ERC20Planning: erc20Planning,
		})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := evmsweep.NewSweepWorker(executions, planning, evmsweep.SweepWorkerConfig{
		Owner: "stale-plan-worker", LeaseDuration: 7 * time.Second,
		ObservationTimeout: time.Second, BroadcastTimeout: time.Second,
		RetryDelay: recoveryRetryDelay, PlanningPageSize: 100,
	}, []evmsweep.SweepWorkerNetwork{network})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

func newClaimNode(t *testing.T, fixture twoLegSigningFixture) *claimNode {
	t.Helper()
	node := &claimNode{
		recoveryNode: &recoveryNode{}, headers: map[int64]*types.Header{},
		native: big.NewInt(0), token: big.NewInt(2_000_000),
	}
	node.advance(t, fixture, 1, databaseClock(t, fixture.db))
	return node
}

func waitOutTheTopUpLease(t *testing.T, fixture twoLegSigningFixture) {
	t.Helper()
	testutil.MustExec(t, fixture.db, `
		SELECT pg_sleep(GREATEST(EXTRACT(EPOCH FROM max(lease_expires_at) - clock_timestamp()) + 0.05, 0))
		  FROM evm_sweep_leg_executions WHERE evm_sweep_item_id = ?`, fixture.item.ID)
}

// Ages the reserved plan's quote and its wallet's observations as a production lease would.
func ageTheTwoLegPlan(t *testing.T, fixture twoLegSigningFixture, by time.Duration) {
	t.Helper()
	interval := fmt.Sprintf("%d microseconds", by.Microseconds())
	testutil.WithTriggersDisabled(t, fixture.db, "evm_sweep_erc20_plans", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE evm_sweep_erc20_plans
			SET fee_quote_started_at = fee_quote_started_at - ?::interval, planned_at = planned_at - ?::interval
			WHERE evm_sweep_item_id = ?`, interval, interval, fixture.item.ID)
	})
	testutil.WithTriggersDisabled(t, fixture.db, "evm_sweep_erc20_balance_observations", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE evm_sweep_erc20_balance_observations
			SET observed_at = observed_at - ?::interval WHERE evm_sweep_item_id = ?`, interval, fixture.item.ID)
	})
}

func topUpIntents(t *testing.T, fixture twoLegSigningFixture) int64 {
	t.Helper()
	return sweepScalar(t, fixture.db, `SELECT count(*) FROM evm_sweep_signed_transaction_intents WHERE evm_sweep_item_id = ?`,
		fixture.item.ID)
}

func treasuryLaneRows(t *testing.T, fixture twoLegSigningFixture) int64 {
	t.Helper()
	return sweepScalar(t, fixture.db, `SELECT count(*) FROM active_evm_address_lanes WHERE blockchain_id = ? AND address = ?`,
		fixture.asset.BlockchainID, sweepTreasuryAddress)
}

func requireEndedUnsigned(t *testing.T, fixture twoLegSigningFixture) {
	t.Helper()
	if got := sweepScalarText(t, fixture.db, `
		SELECT execution.attention_reason_code || '/' || item.skip_reason_code || '/' || reservation.release_reason_code
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_items AS item ON item.id = execution.evm_sweep_item_id
		  JOIN evm_sweep_fee_reservations AS reservation ON reservation.id = execution.fee_reservation_id
		 WHERE execution.evm_sweep_item_id = ?`, fixture.item.ID); got !=
		"plan_expired_unsigned/plan_expired_unsigned/plan_expired_unsigned" {
		t.Fatalf("the plan reads %q, want it ended unsigned", got)
	}
	if rows := treasuryLaneRows(t, fixture); rows != 0 {
		t.Fatalf("the ended plan still holds the treasury lane: %d rows", rows)
	}
	if signed := topUpIntents(t, fixture); signed != 0 {
		t.Fatalf("an ended plan signed %d intents", signed)
	}
}

// A 429 on the head read must not strand the top-up: the next claim observes the wallet again and signs, although
// the plan's quote and observation went stale while the lease ran out.
func TestAnEVMTopUpThatMissedItsClaimSignsOnTheNextOne(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	node := newClaimNode(t, fixture)
	node.headErr = rateLimited{}
	worker := claimWorker(t, fixture, fixture.db, node)
	ctx := context.Background()

	var nodeErr *evmsweep.SweepWorkerNodeError
	if err := worker.ProcessNext(ctx); !errors.As(err, &nodeErr) {
		t.Fatalf("the rate-limited claim returned %v, want a node error", err)
	}
	if signed := topUpIntents(t, fixture); signed != 0 {
		t.Fatalf("the missed claim signed %d intents", signed)
	}
	waitOutTheTopUpLease(t, fixture)
	ageTheTwoLegPlan(t, fixture, 3*time.Minute)
	node.advance(t, fixture, 2, databaseClock(t, fixture.db))
	node.headErr = nil

	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("the next claim after the miss: %v", err)
	}
	if signed := topUpIntents(t, fixture); signed != 1 || len(node.sent) != 1 {
		t.Fatalf("the next claim signed %d intents and sent %d, want the top-up once", signed, len(node.sent))
	}
}

// A ceiling the head's base fee has passed is never signed; the plan ends at once and the treasury goes back.
func TestAnEVMTopUpWhoseCeilingTheHeadPassedEndsAtOnce(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	node := newClaimNode(t, fixture)
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := claimWorker(t, fixture, runtime, node)
		node.head.BaseFee = big.NewInt(1_000)
		if err := worker.ProcessNext(context.Background()); !errors.Is(err, evmsweep.ErrStalePlanEvidence) {
			t.Fatalf("a claim under a base fee above the ceiling returned %v, want %v", err, evmsweep.ErrStalePlanEvidence)
		}
	})
	requireEndedUnsigned(t, fixture)
}

// Two misses in a row give the treasury back at once instead of holding it, and the network's payouts, another lease.
func TestAnEVMTopUpThatMissesTwiceGivesTheTreasuryBackAtOnce(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	node := newClaimNode(t, fixture)
	node.headErr = rateLimited{}
	worker := claimWorker(t, fixture, fixture.db, node)
	ctx := context.Background()

	if err := worker.ProcessNext(ctx); err == nil {
		t.Fatal("the first rate-limited claim reported success")
	}
	if rows := treasuryLaneRows(t, fixture); rows != 1 {
		t.Fatalf("after one miss the treasury lane has %d rows, want the plan's one", rows)
	}
	waitOutTheTopUpLease(t, fixture)
	if err := worker.ProcessNext(ctx); err == nil {
		t.Fatal("the second rate-limited claim reported success")
	}
	requireEndedUnsigned(t, fixture)
}

// The pending nonce's own observation, taken at the checkpoint as the worker would before the prepare.
func nonceObservationNow(
	t *testing.T, fixture twoLegSigningFixture, lease evmsweep.PreparationLease,
) evmsweep.PendingNonceObservation {
	t.Helper()
	authority, err := fixture.store.ObservationAuthorityForLease(context.Background(), lease)
	if err != nil {
		t.Fatalf("observation authority: %v", err)
	}
	confirmed := uint64(0)
	return evmsweep.PendingNonceObservation{
		PendingNonce: 0, HeadBaseFeeAtomic: big.NewInt(0), ConfirmedNonce: &confirmed,
		BlockchainID: authority.BlockchainID, EIP155ChainID: authority.EIP155ChainID,
		SourceAddress: authority.SourceAddress, CheckpointID: authority.CheckpointID,
		CheckpointVersion: authority.CheckpointVersion, ReferenceBlockID: authority.ReferenceBlockID,
		ReferenceBlockPosition: authority.ReferenceBlockPosition, ReferenceBlockHash: authority.ReferenceBlockHash,
		ObservedAt: authority.ObservedAt, ProviderID: preparationProviderID,
	}
}

func claimTheTopUp(t *testing.T, fixture twoLegSigningFixture) evmsweep.PreparationLease {
	t.Helper()
	lease, err := fixture.store.ClaimPreparation(context.Background(), "stale-plan-worker", 2*time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID})
	if err != nil || lease == nil {
		t.Fatalf("claim the top-up: lease=%v err=%v", lease, err)
	}
	return *lease
}

// The same 13 blocks are 5.9 s on BSC and two and a half minutes on Ethereum: the window is chain time.
func TestTheObservationWindowIsChainTimeNotABlockCount(t *testing.T) {
	t.Parallel()
	for _, network := range []struct {
		name    string
		spacing time.Duration
		fresh   bool
	}{
		{"BSC, 0.45 s blocks", 450 * time.Millisecond, true},
		{"Ethereum, 12 s blocks", 12 * time.Second, false},
	} {
		t.Run(network.name, func(t *testing.T) {
			fixture := newTwoLegSigningFixture(t)
			start := databaseClock(t, fixture.db).Add(-13 * network.spacing)
			timeTheFixtureBlock(t, fixture, start)
			for block := int64(1); block <= 13; block++ {
				appendTimedBlock(t, fixture, fixture.block.Position+block,
					fmt.Sprintf("0x%064x", fixture.block.Position+block+20_000),
					start.Add(time.Duration(block)*network.spacing))
			}
			lease := claimTheTopUp(t, fixture)
			_, err := fixture.store.PrepareSignedAttempt(context.Background(), lease,
				nonceObservationNow(t, fixture, lease))
			if network.fresh && err != nil {
				t.Fatalf("13 blocks of %s after the plan: %v", network.spacing, err)
			}
			if !network.fresh && !errors.Is(err, evmsweep.ErrStalePlanEvidence) {
				t.Fatalf("13 blocks of %s after the plan returned %v, want %v",
					network.spacing, err, evmsweep.ErrStalePlanEvidence)
			}
		})
	}
}

// Every scanner poll bumps the checkpoint's version and most move the reference; the nonce read before either
// still anchors on a canonical block.
func TestAScannerPollAfterTheNonceReadDoesNotRefuseTheTopUp(t *testing.T) {
	t.Parallel()
	for _, poll := range []struct {
		name  string
		moved bool
	}{{"no new block", false}, {"a new block", true}} {
		t.Run(poll.name, func(t *testing.T) {
			fixture := newTwoLegSigningFixture(t)
			lease := claimTheTopUp(t, fixture)
			observation := nonceObservationNow(t, fixture, lease)
			if poll.moved {
				at := databaseClock(t, fixture.db)
				timeTheFixtureBlock(t, fixture, at.Add(-time.Second))
				appendTimedBlock(t, fixture, fixture.block.Position+1,
					fmt.Sprintf("0x%064x", fixture.block.Position+30_000), at)
			} else {
				testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints SET version = version + 1,
					last_successful_scan_at = clock_timestamp(), updated_at = clock_timestamp() WHERE id = ?`,
					fixture.checkpoint.ID)
			}
			if _, err := fixture.store.PrepareSignedAttempt(context.Background(), lease, observation); err != nil {
				t.Fatalf("a poll between the nonce read and the prepare refused the top-up: %v", err)
			}
			if signed := topUpIntents(t, fixture); signed != 1 {
				t.Fatalf("signed %d intents, want the top-up", signed)
			}
		})
	}
}

// No failure at all: the first claim comes after the quote's 15 s and still signs.
func TestAnEVMTopUpClaimedSixteenSecondsAfterItsReservationSigns(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	ageTheTwoLegPlan(t, fixture, 16*time.Second)
	lease := claimTheTopUp(t, fixture)
	if _, err := fixture.store.PrepareSignedAttempt(context.Background(), lease,
		nonceObservationNow(t, fixture, lease)); err != nil {
		t.Fatalf("a healthy claim 16 s after the reservation: %v", err)
	}
}

// A native plan is signed on the wallet's newest look only while that look still holds what the plan was built on.
func TestANativePlanItsWalletNoLongerFundsIsNotSigned(t *testing.T) {
	t.Parallel()
	fixture := newPreparedNativeFixture(t)
	advanceNativeFreshnessReference(t, fixture.nativeObservationFixture, 1)
	short := new(big.Int).Sub(fixture.plan.BalanceCeilingAtomic.Coefficient(), big.NewInt(1))
	if _, _, err := fixture.nativeObservationFixture.store.ObserveNativeBalance(
		context.Background(), fixture.item.ID, nativeObservationNetwork(t, fixture.nativeObservationFixture,
			"balance-rpc", &fakeNativeBalanceNode{chainID: big.NewInt(8453), balance: short}),
	); err != nil {
		t.Fatalf("observe the wallet again: %v", err)
	}
	_, err := fixture.store.PrepareSignedAttempt(context.Background(), fixture.lease,
		nativeNonceObservation(t, fixture.db, fixture.lease, 0))
	if !errors.Is(err, evmsweep.ErrStalePlanEvidence) {
		t.Fatalf("a plan its wallet no longer funds returned %v, want %v", err, evmsweep.ErrStalePlanEvidence)
	}
	if signed := sweepScalar(t, fixture.db, `SELECT count(*) FROM evm_sweep_signed_transaction_intents
		WHERE evm_sweep_item_id = ?`, fixture.item.ID); signed != 0 {
		t.Fatalf("the unfunded plan signed %d intents", signed)
	}
}
