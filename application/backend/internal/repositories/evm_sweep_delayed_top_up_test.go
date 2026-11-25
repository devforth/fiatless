package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/confirmationworker"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// The token leg needs a fresh balance observation, not a re-quote: the top-up already paid its fee ceiling.

func settleTwoLegGasTopUp(
	t *testing.T,
	fixture twoLegSigningFixture,
) models.ChainBlock {
	t.Helper()
	lease, err := fixture.store.ClaimPreparation(
		t.Context(), "delayed-top-up-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim the gas top-up: %v", err)
	}
	if lease.Kind != "gas_top_up" {
		t.Fatalf("claimed %s, want the gas top-up first", lease.Kind)
	}
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, signingNonceObservation(t, fixture.db, *lease, 0),
	)
	if err != nil {
		t.Fatalf("sign the gas top-up: %v", err)
	}
	if err := fixture.store.BroadcastInitial(
		t.Context(), *prepared, 30*time.Second, time.Second,
		func(context.Context, []byte) (string, error) { return prepared.TxHash, nil },
	); err != nil {
		t.Fatalf("broadcast the gas top-up: %v", err)
	}

	writeSweepCanonicalNativeTransfer(t, sweepCanonicalTransfer{
		db: fixture.db, asset: fixture.asset, block: fixture.block,
		txHash: prepared.TxHash,
		sender: sweepTreasuryAddress, recipient: strings.ToLower(*fixture.wallet.Address),
		principalAtomic: fixture.topUp.ValueAtomic.Coefficient().String(),
		// Read from the plan: a constant could exceed the hold, refused as an unnamed settlement conflict.
		feeAtomic: twoLegLegMaximumFee(t, fixture, "gas_top_up"),
	})
	adoptSweepAllowlistRevision(t, fixture.db, fixture.asset, 2)
	if _, err := fixture.store.SettleNextCanonicalSweep(
		t.Context(), "delayed-top-up-settlement",
		[]uuid.UUID{fixture.asset.BlockchainID},
	); err != nil {
		t.Fatalf("link the gas top-up's canonical transfer: %v", err)
	}

	next := advanceERC20FreshnessReference(t, fixture.erc20ObservationFixture, 1)
	processor, err := confirmationworker.NewProcessor(
		fixture.db, "delayed-top-up-confirmation-worker",
	)
	if err != nil {
		t.Fatal(err)
	}
	if err := processor.ProcessNext(
		context.Background(), fixture.asset.BlockchainID, confirmationTestStream,
	); err != nil {
		t.Fatalf("confirm the gas top-up: %v", err)
	}
	settled, err := fixture.store.SettleNextCanonicalSweep(
		t.Context(), "delayed-top-up-settlement",
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("settle the gas top-up: %v", err)
	}
	if !settled.Settled {
		t.Fatalf("gas top-up settlement = %+v, want the leg settled", settled)
	}
	if settled.ItemSettled {
		t.Fatal("the item closed while its token leg had not run")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items WHERE id = ? AND status = 'reserved'
	`, fixture.item.ID); got != 1 {
		t.Fatal("the item left 'reserved' with a leg still to run")
	}
	return next
}

func twoLegLegMaximumFee(
	t *testing.T,
	fixture twoLegSigningFixture,
	kind string,
) string {
	t.Helper()
	var atomic string
	result := fixture.db.Raw(`
		SELECT leg.maximum_fee_atomic::text
		  FROM evm_sweep_erc20_plan_legs AS leg
		 WHERE leg.erc20_plan_id = ? AND leg.kind = ?
	`, fixture.planID, kind).Scan(&atomic)
	if result.Error != nil || result.RowsAffected != 1 || atomic == "" {
		t.Fatalf("read the %s leg's maximum fee: rows=%d err=%v",
			kind, result.RowsAffected, result.Error)
	}
	return atomic
}

func TestTwoLegSweepTokenLegRequiresFreshEvidenceAfterItsTopUpSettles(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	planned := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_erc20_balance_observations
		 WHERE evm_sweep_item_id = ?
	`, fixture.item.ID)
	if planned != 1 {
		t.Fatalf("the plan was built from %d observations, want 1", planned)
	}
	settleTwoLegGasTopUp(t, fixture)

	lease, err := fixture.store.ClaimPreparation(
		t.Context(), "delayed-token-worker", time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID},
	)
	if err != nil {
		t.Fatalf("claim the token leg after its top-up settled: %v", err)
	}
	if lease.Kind != "token_transfer" || lease.LegOrdinal != 1 {
		t.Fatalf("claimed %s at ordinal %d, want the dependent token transfer",
			lease.Kind, lease.LegOrdinal)
	}

	// The nonce reading is current, so only the plan-evidence gate can refuse this.
	if _, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, currentReferenceNonceObservation(t, fixture, *lease, 0),
	); !errors.Is(err, evmsweep.ErrExecutionConflict) {
		t.Fatalf("the token leg signed against pre-top-up evidence: %v", err)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE evm_sweep_leg_execution_id = ?
	`, lease.ExecutionID); got != 0 {
		t.Fatal("a refused token leg still produced signed bytes")
	}

	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)

	node := &fakeERC20BalanceNode{
		chainID:       big.NewInt(8453),
		tokenBalance:  big.NewInt(2_000_000),
		nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}
	observation, _, err := fixture.erc20ObservationFixture.store.ObserveERC20Balances(
		t.Context(), fixture.item.ID,
		erc20ObservationNetwork(
			t, fixture.erc20ObservationFixture, "delayed-token-rpc", node,
		),
	)
	if err != nil {
		t.Fatalf("re-observe the source after its top-up settled: %v", err)
	}
	if observation.ID == uuid.Nil {
		t.Fatal("the re-observation wrote no evidence")
	}

	attempt, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, currentReferenceNonceObservation(t, fixture, *lease, 0),
	)
	if err != nil {
		t.Fatalf("the token leg refused to sign against fresh evidence: %v", err)
	}
	if attempt == nil || attempt.TxHash == "" {
		t.Fatal("the token leg produced no signed transaction")
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE id = ? AND kind = 'token_transfer' AND source_address = ?
	`, lease.ExecutionID, strings.ToLower(*fixture.wallet.Address)); got != 1 {
		t.Fatal("the signed token leg does not spend from the deposit wallet")
	}
}

// The head read fails on purpose: the re-observation must already be durable when the tick errors.
func TestTwoLegSweepWorkerTakesTheFreshReadingItself(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	settleTwoLegGasTopUp(t, fixture)

	before := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_erc20_balance_observations
		 WHERE evm_sweep_item_id = ?
	`, fixture.item.ID)

	node := &headlessSweepWorkerNode{
		unobservableSweepNode: unobservableSweepNode{},
		chainID:               big.NewInt(8453),
		tokenBalance:          big.NewInt(2_000_000),
		nativeBalance:         new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}
	worker := newSweepWorkerOverNode(
		t, fixture.db, fixture.asset, node, fixture.resolver,
	)
	if err := worker.ProcessNext(context.Background()); err == nil {
		t.Fatal("a tick whose node cannot read the head reported success")
	}

	after := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_erc20_balance_observations
		 WHERE evm_sweep_item_id = ?
	`, fixture.item.ID)
	if after != before+1 {
		t.Fatalf("observations for the item = %d, want %d — the worker never took "+
			"the fresh reading the dependent token leg cannot sign without",
			after, before+1)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE evm_sweep_leg_execution_id IN (
		     SELECT id FROM evm_sweep_leg_executions
		      WHERE evm_sweep_item_id = ? AND kind = 'token_transfer'
		 )
	`, fixture.item.ID); got != 0 {
		t.Fatal("the failing tick signed the token leg anyway")
	}
}

type headlessSweepWorkerNode struct {
	unobservableSweepNode
	chainID       *big.Int
	tokenBalance  *big.Int
	nativeBalance *big.Int
}

func (node *headlessSweepWorkerNode) ChainID(context.Context) (*big.Int, error) {
	return new(big.Int).Set(node.chainID), nil
}

func (node *headlessSweepWorkerNode) ERC20BalanceAtCanonicalHash(
	context.Context, common.Address, common.Address, common.Hash,
) (*big.Int, error) {
	return new(big.Int).Set(node.tokenBalance), nil
}

func (node *headlessSweepWorkerNode) BalanceAtCanonicalHash(
	context.Context, common.Address, common.Hash,
) (*big.Int, error) {
	return new(big.Int).Set(node.nativeBalance), nil
}

// Not nativeNonceObservation: after a settled top-up the plan's reference is a block behind.
func currentReferenceNonceObservation(
	t *testing.T,
	fixture twoLegSigningFixture,
	lease evmsweep.PreparationLease,
	pending uint64,
) evmsweep.PendingNonceObservation {
	t.Helper()
	var row struct {
		CheckpointID      uuid.UUID `gorm:"column:checkpoint_id"`
		CheckpointVersion int64     `gorm:"column:checkpoint_version"`
		BlockID           uuid.UUID `gorm:"column:block_id"`
		BlockPosition     int64     `gorm:"column:block_position"`
		BlockHash         string    `gorm:"column:block_hash"`
	}
	result := fixture.db.Raw(`
		SELECT checkpoint.id AS checkpoint_id,
		       checkpoint.version AS checkpoint_version,
		       block.id AS block_id, block.position AS block_position,
		       block.block_hash
		  FROM chain_sync_checkpoints AS checkpoint
		  JOIN confirmation_policy_heads AS head
		    ON head.blockchain_id = checkpoint.blockchain_id
		  JOIN confirmation_policies AS policy
		    ON policy.id = head.policy_id AND policy.version = head.policy_version
		  JOIN chain_blocks AS block
		    ON block.blockchain_id = checkpoint.blockchain_id
		   AND block.position =
		       checkpoint.next_position - policy.required_confirmation_count
		 WHERE checkpoint.blockchain_id = ?
		   AND checkpoint.stream = 'live:evm:canonical:v1'
	`, fixture.asset.BlockchainID).Scan(&row)
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("read the current confirmed reference: rows=%d err=%v",
			result.RowsAffected, result.Error)
	}
	return evmsweep.PendingNonceObservation{
		PendingNonce: pending, BlockchainID: fixture.asset.BlockchainID,
		EIP155ChainID: 8453, SourceAddress: lease.SourceAddress,
		CheckpointID: row.CheckpointID, CheckpointVersion: row.CheckpointVersion,
		ReferenceBlockID: row.BlockID, ReferenceBlockPosition: row.BlockPosition,
		ReferenceBlockHash: strings.ToLower(row.BlockHash),
		ObservedAt:         databaseClock(t, fixture.db),
		ProviderID:         preparationProviderID,
		HeadBaseFeeAtomic:  big.NewInt(0),
		// The node's answer at the reference agrees with the count.
		ConfirmedNonce: &pending,
	}
}

// The rows are trigger-immutable, so the guard is lifted for this write only.
func ageTwoLegPlanEvidence(
	t *testing.T,
	fixture twoLegSigningFixture,
	age time.Duration,
) {
	t.Helper()
	for _, table := range []string{
		"evm_sweep_erc20_plans", "evm_sweep_erc20_balance_observations",
	} {
		if err := fixture.db.Exec(
			"ALTER TABLE " + table + " DISABLE TRIGGER USER").Error; err != nil {
			t.Fatalf("lift %s immutability: %v", table, err)
		}
	}
	defer func() {
		for _, table := range []string{
			"evm_sweep_erc20_plans", "evm_sweep_erc20_balance_observations",
		} {
			if err := fixture.db.Exec(
				"ALTER TABLE " + table + " ENABLE TRIGGER USER").Error; err != nil {
				t.Fatalf("restore %s immutability: %v", table, err)
			}
		}
	}()
	interval := fmt.Sprintf("%d microseconds", age.Microseconds())
	if err := fixture.db.Exec(`
		UPDATE evm_sweep_erc20_plans
		   SET fee_quote_started_at = fee_quote_started_at - CAST(? AS INTERVAL),
		       planned_at = planned_at - CAST(? AS INTERVAL)
		 WHERE id = ?
	`, interval, interval, fixture.planID).Error; err != nil {
		t.Fatalf("age the ERC-20 plan quote: %v", err)
	}
	if err := fixture.db.Exec(`
		UPDATE evm_sweep_erc20_balance_observations
		   SET observed_at = observed_at - CAST(? AS INTERVAL)
		 WHERE evm_sweep_item_id = ?
	`, interval, fixture.item.ID).Error; err != nil {
		t.Fatalf("age the ERC-20 balance observation: %v", err)
	}
}
