package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const recoveryChainID = 8453

// recoveryNode answers the calls the reconciliation task makes; planning calls still refuse.
type recoveryNode struct {
	unobservableSweepNode
	found      *types.Transaction
	lookupErr  error
	pending    uint64
	pendingErr error
	lookups    int
	sent       [][]byte
	sendErr    error

	// The nonce at the block eth_getTransactionCount names, and what it was asked.
	canonicalNonce uint64
	// Per block, overriding canonicalNonce.
	noncesAt map[common.Hash]uint64
	// Per account, overriding both.
	noncesFor  map[common.Address]uint64
	nonceErr   error
	nonceReads []gethrpc.BlockNumberOrHash
	baseFee    *big.Int
	headErr    error
	noHead     bool
	// found is reported mined rather than pending.
	mined bool
}

func (node *recoveryNode) CallContext(_ context.Context, result any, method string, args ...any) error {
	if method != "eth_getTransactionCount" || len(args) != 2 {
		return errors.New("recovery node answers only eth_getTransactionCount")
	}
	selector, ok := args[1].(gethrpc.BlockNumberOrHash)
	if !ok {
		return errors.New("the nonce was not read at a block selector")
	}
	node.nonceReads = append(node.nonceReads, selector)
	if node.nonceErr != nil {
		return node.nonceErr
	}
	nonce := hexutil.Uint64(node.canonicalNonce)
	if selector.BlockHash != nil {
		if answer, ok := node.noncesAt[*selector.BlockHash]; ok {
			nonce = hexutil.Uint64(answer)
		}
	}
	if account, ok := args[0].(common.Address); ok {
		if answer, ok := node.noncesFor[account]; ok {
			nonce = hexutil.Uint64(answer)
		}
	}
	*(result.(**hexutil.Uint64)) = &nonce
	return nil
}

func (node *recoveryNode) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	if node.headErr != nil || node.noHead {
		return nil, node.headErr
	}
	return &types.Header{Number: big.NewInt(1_000), BaseFee: node.baseFee}, nil
}

func (node *recoveryNode) ChainID(context.Context) (*big.Int, error) {
	return big.NewInt(recoveryChainID), nil
}

func (node *recoveryNode) TransactionByHash(
	context.Context, common.Hash,
) (*types.Transaction, bool, error) {
	node.lookups++
	if node.lookupErr != nil {
		return nil, false, node.lookupErr
	}
	if node.found == nil {
		return nil, false, ethereum.NotFound
	}
	return node.found, !node.mined, nil
}

func (node *recoveryNode) PendingNonceAt(context.Context, common.Address) (uint64, error) {
	return node.pending, node.pendingErr
}

func (node *recoveryNode) SendRawTransaction(_ context.Context, wire []byte) (common.Hash, error) {
	node.sent = append(node.sent, wire)
	if node.sendErr != nil {
		return common.Hash{}, node.sendErr
	}
	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(wire); err != nil {
		return common.Hash{}, err
	}
	return transaction.Hash(), nil
}

// The retry delay must outlast one statement: the case guard refuses a retry scheduled in its past.
const recoveryRetryDelay = 20 * time.Millisecond

func newRecoveryWorker(
	t *testing.T,
	db *gorm.DB,
	fixture preparedFixture,
	node *recoveryNode,
) *evmsweep.SweepWorker {
	t.Helper()
	return newRecoveryWorkerWithGrace(t, db, fixture, node, recoveryRetryDelay)
}

// The retry delay doubles as the grace before a broadcast leg is asked about.
func newRecoveryWorkerWithGrace(
	t *testing.T,
	db *gorm.DB,
	fixture preparedFixture,
	node *recoveryNode,
	retryDelay time.Duration,
) *evmsweep.SweepWorker {
	t.Helper()
	return newRecoveryWorkerOver(t, db, fixture.asset, fixture.resolver, node, retryDelay)
}

func newRecoveryWorkerOver(
	t *testing.T,
	db *gorm.DB,
	asset outboundAssetFixture,
	resolver evmsweep.SourceSignerResolver,
	node *recoveryNode,
	retryDelay time.Duration,
) *evmsweep.SweepWorker {
	t.Helper()
	policies := sweepPolicySet(t, asset)
	planning, err := evmsweep.NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	executions, err := evmsweep.NewExecutionStore(db, policies, resolver)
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
		asset.BlockchainID, recoveryChainID, preparationProviderID, node, feePolicy,
		models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatal(err)
	}
	erc20Planning, err := evmsweep.NewERC20PlanningNetwork(
		asset.BlockchainID, recoveryChainID, preparationProviderID, node, feePolicy,
		models.WithdrawalFeePolicyNormal)
	if err != nil {
		t.Fatal(err)
	}
	network, err := evmsweep.NewSweepWorkerNetwork(
		asset.BlockchainID, recoveryChainID, preparationProviderID, node,
		evmsweep.SweepPlanningViews{
			NativeObservation: nativeObservation, ERC20Observation: erc20Observation,
			NativePlanning: nativePlanning, ERC20Planning: erc20Planning,
		})
	if err != nil {
		t.Fatal(err)
	}
	worker, err := evmsweep.NewSweepWorker(executions, planning, evmsweep.SweepWorkerConfig{
		Owner: "evm-recovery-worker", LeaseDuration: time.Minute,
		ObservationTimeout: 5 * time.Second, BroadcastTimeout: 5 * time.Second,
		RetryDelay: retryDelay, PlanningPageSize: 100,
	}, []evmsweep.SweepWorkerNetwork{network})
	if err != nil {
		t.Fatal(err)
	}
	return worker
}

func testSweepFeePolicy() evmoutbound.NetworkPolicy {
	return evmoutbound.NetworkPolicy{
		GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
		FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
		MaximumFeePerGasAtomic: big.NewInt(1_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
	}
}

// runSweepLaneTask runs the lane's own scheduled task, found by name.
func runSweepLaneTask(t *testing.T, worker *evmsweep.SweepWorker, name string) {
	t.Helper()
	for _, task := range worker.Tasks(evmsweep.SweepTaskConfig{
		Owner: "evm-recovery-worker", LeaseDuration: time.Minute,
		PlanningPageSize: 100, PollInterval: time.Minute,
	}) {
		if task.Name == name {
			if err := task.Do(context.Background()); err != nil {
				t.Fatalf("task %s: %v", name, err)
			}
			return
		}
	}
	t.Fatalf("the EVM sweep lane schedules no %s task", name)
}

// escalateSweepByRefusedResends spends the case's whole budget on resends the node refuses.
func escalateSweepByRefusedResends(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
	t.Helper()
	for tick := 0; tick < 60; tick++ {
		if sweepReconciliationState(t, fixture.db, prepared).CaseStatus == "operator_attention" {
			return
		}
		authorization := authorizeSweepRebroadcastForTest(t, fixture)
		if _, err := fixture.store.RebroadcastSweepReconciliation(
			t.Context(), authorization, 30*time.Second, time.Second, recoveryRetryDelay,
			func(context.Context, uuid.UUID, string) (uint64, error) { return authorization.Nonce, nil },
			func(context.Context, evmsweep.SweepRebroadcastRequest) (string, error) {
				return "", errors.New("node refused the transaction")
			},
		); err != nil && !errors.Is(err, evmsweep.ErrSweepReconciliationEscalated) {
			t.Fatalf("refused resend %d: %v", tick, err)
		}
		time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	}
	t.Fatalf("the case never escalated: %+v", sweepReconciliationState(t, fixture.db, prepared))
}

type recoveredSweep struct {
	sweepReconciliationSnapshot
	recoveredCase
}

type recoveredCase struct {
	AttentionAt     *time.Time `gorm:"column:attention_requested_at"`
	ResolutionActor *string    `gorm:"column:resolution_actor_id"`
	CaseAttempts    int        `gorm:"column:case_attempts"`
	Hold            string     `gorm:"column:hold_status"`
}

func loadRecoveredSweep(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) recoveredSweep {
	t.Helper()
	var state recoveredCase
	if err := fixture.db.Raw(`
		SELECT reconciliation.attention_requested_at, reconciliation.resolution_actor_id,
		       reconciliation.attempt_count AS case_attempts, reservation.status AS hold_status
		  FROM evm_sweep_reconciliation_cases AS reconciliation
		  JOIN evm_sweep_leg_executions AS execution
		    ON execution.id = reconciliation.evm_sweep_leg_execution_id
		  JOIN evm_sweep_fee_reservations AS reservation
		    ON reservation.id = execution.fee_reservation_id
		 WHERE execution.id = ?`, prepared.ExecutionID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return recoveredSweep{
		sweepReconciliationSnapshot: sweepReconciliationState(t, fixture.db, prepared),
		recoveredCase:               state,
	}
}

func TestAnEscalatedEVMSweepCaseAdoptsItsLandedTransaction(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	escalateSweepByRefusedResends(t, fixture, prepared)
	before := loadRecoveredSweep(t, fixture, prepared)

	seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")
	node := &recoveryNode{pending: prepared.Nonce + 1}
	// As the role the lane runs as, so a missing grant fails here and not on a deployment.
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		runSweepLaneTask(t, newRecoveryWorker(t, runtime, fixture, node),
			"canonical-evm-sweep-reconciliation")
	})

	after := loadRecoveredSweep(t, fixture, prepared)
	if after.CaseStatus != "resolved" || after.Resolution == nil ||
		*after.Resolution != "observed_exact_transaction" ||
		after.Execution != "broadcast" || after.Allocation != "broadcast" || after.Hold != "active" {
		t.Fatalf("after the landing the leg is %+v, want broadcast with its hold kept", after)
	}
	if after.ResolutionActor == nil || *after.ResolutionActor != "evm-recovery-worker" {
		t.Fatalf("resolved by %v, want the adopting worker", after.ResolutionActor)
	}
	if after.Attention == nil || before.Attention == nil || *after.Attention != *before.Attention ||
		after.AttentionAt == nil || !after.AttentionAt.Equal(*before.AttentionAt) ||
		after.CaseAttempts != before.CaseAttempts || after.Attempts != before.Attempts {
		t.Fatalf("the operator evidence moved: before %+v, after %+v", before, after)
	}
	if node.lookups != 0 || len(node.sent) != 0 {
		t.Fatalf("adoption asked the node %d times and sent %d times", node.lookups, len(node.sent))
	}

	// Settlement then takes it like any broadcast leg.
	result, err := settleSweepOnce(t, fixture)
	if err != nil || !result.Linked {
		t.Fatalf("settle the adopted leg = %+v, %v; want it linked", result, err)
	}
}

// The node may have pruned the transaction; the scanner has not.
func TestALandedEVMSweepIsAdoptedWithoutAskingTheNode(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")
	node := &recoveryNode{pending: prepared.Nonce + 1}

	runSweepLaneTask(t, newRecoveryWorker(t, fixture.db, fixture, node),
		"canonical-evm-sweep-reconciliation")
	state := loadRecoveredSweep(t, fixture, prepared)
	if state.CaseStatus != "resolved" || state.Execution != "broadcast" ||
		state.Allocation != "broadcast" || state.Hold != "active" {
		t.Fatalf("the landed leg is %+v, want broadcast", state)
	}
	if node.lookups != 0 || len(node.sent) != 0 {
		t.Fatal("a landed leg was looked up or sent")
	}
}

func TestAnEscalatedEVMSweepCaseIgnoresARevertedOrForeignLanding(t *testing.T) {
	t.Parallel()
	for name, land := range map[string]func(*testing.T, preparedFixture, evmsweep.PreparedSweepAttempt){
		"reverted": func(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
			seedRevertedSweepTransaction(t, fixture, prepared.TxHash)
		},
		"foreign": func(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
			seedSweepCanonicalTransaction(t, fixture, foreignSweepHash(prepared.TxHash), "detected")
		},
	} {
		for _, escalated := range []bool{true, false} {
			t.Run(fmt.Sprintf("%s/escalated=%t", name, escalated), func(t *testing.T) {
				fixture, prepared := driveSweepToReconciliation(t)
				if escalated {
					escalateSweepByRefusedResends(t, fixture, prepared)
				}
				land(t, fixture, prepared)
				runSweepLaneTask(t, newRecoveryWorker(t, fixture.db, fixture, &recoveryNode{}),
					"canonical-evm-sweep-reconciliation")
				state := loadRecoveredSweep(t, fixture, prepared)
				if state.CaseStatus == "resolved" || state.Execution != "reconciliation_required" ||
					state.Hold != "active" {
					t.Fatalf("a %s landing moved the leg: %+v", name, state)
				}
			})
		}
	}
}

// Evidence that cannot say what landed stays with the operator, and the lane stays healthy.
func TestAnEscalatedSweepWithInvalidEvidenceIsLeftToTheOperator(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	testutil.MustExec(t, fixture.db,
		`ALTER TABLE evm_sweep_signed_transaction_intents DISABLE TRIGGER evm_sweep_signed_intents_immutable`)
	testutil.MustExec(t, fixture.db, `
		UPDATE evm_sweep_signed_transaction_intents SET signed_transaction_bytes = ?
		 WHERE evm_sweep_leg_execution_id = ?`, []byte("not the signed bytes"), prepared.ExecutionID)
	testutil.MustExec(t, fixture.db,
		`ALTER TABLE evm_sweep_signed_transaction_intents ENABLE TRIGGER evm_sweep_signed_intents_immutable`)
	if _, err := fixture.store.ClaimSweepReconciliation(t.Context(), reconciliationWorker, time.Minute,
		[]uuid.UUID{fixture.asset.BlockchainID}); !errors.Is(err, evmsweep.ErrSweepReconciliationEscalated) {
		t.Fatalf("claim a case with corrupted bytes = %v, want escalation", err)
	}
	landSweep(t, fixture, prepared)

	runSweepLaneTask(t, newRecoveryWorker(t, fixture.db, fixture, &recoveryNode{}),
		"canonical-evm-sweep-reconciliation")
	if state := loadRecoveredSweep(t, fixture, prepared); state.CaseStatus != "operator_attention" ||
		state.Attention == nil || *state.Attention != "reconciliation_evidence_invalid" {
		t.Fatalf("the invalid-evidence case is %+v, want it left to the operator", state)
	}
}

// escalateSweepCase escalates in one step: the node answers with bytes that are not ours.
func escalateSweepCase(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
	t.Helper()
	lease := claimSweepReconciliationLease(t, fixture)
	observation, err := evmsweep.NewFoundSweepReconciliationObservation(
		preparationProviderID, foreignSweepHash(prepared.TxHash), []byte{0x01})
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := fixture.store.ApplySweepReconciliationObservation(
		t.Context(), lease, observation, time.Second,
	); !errors.Is(err, evmsweep.ErrSweepReconciliationEscalated) {
		t.Fatalf("escalate the case: %v", err)
	}
}

// The schema pins the one exit: the exact landing, with everything the operator saw left in place.
func TestAnEscalatedSweepCaseResolvesOnlyOnItsExactLandedTransaction(t *testing.T) {
	t.Parallel()
	const resolve = `
		UPDATE evm_sweep_reconciliation_cases
		   SET status = 'resolved', resolution_code = 'observed_exact_transaction',
		       resolution_actor_id = 'hand-adoption', resolved_at = clock_timestamp(),
		       updated_at = clock_timestamp()%s
		 WHERE evm_sweep_leg_execution_id = ? AND status = 'operator_attention'`
	for name, tc := range map[string]struct {
		land  func(*testing.T, preparedFixture, evmsweep.PreparedSweepAttempt)
		extra string
	}{
		"nothing landed": {},
		"a reverted landing": {land: func(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
			seedRevertedSweepTransaction(t, fixture, prepared.TxHash)
		}},
		"rewritten attention":      {land: landSweep, extra: ", attention_reason_code = 'rewritten_by_hand'"},
		"a spent attempt":          {land: landSweep, extra: ", attempt_count = attempt_count + 1"},
		"a moved fence":            {land: landSweep, extra: ", lease_fencing_token = lease_fencing_token + 1"},
		"rewritten error evidence": {land: landSweep, extra: ", last_safe_error_code = 'rewritten_by_hand'"},
		"rewritten context":        {land: landSweep, extra: `, safe_context = '{"hand":true}'::jsonb`},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared := driveSweepToReconciliation(t)
			escalateSweepCase(t, fixture, prepared)
			if tc.land != nil {
				tc.land(t, fixture, prepared)
			}
			err := fixture.db.Exec(strings.Replace(resolve, "%s", tc.extra, 1), prepared.ExecutionID).Error
			if postgresCode(err) != "55000" || !strings.Contains(err.Error(),
				"an escalated EVM sweep reconciliation may only adopt its exact landed transaction") {
				t.Fatalf("resolution with %s = %v, want the 55000 exact-landing refusal", name, err)
			}
		})
	}
	t.Run("the exact landing, and then the case is terminal", func(t *testing.T) {
		fixture, prepared := driveSweepToReconciliation(t)
		escalateSweepCase(t, fixture, prepared)
		landSweep(t, fixture, prepared)
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`
				UPDATE evm_sweep_nonce_allocations SET status = 'broadcast',
				       broadcast_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE evm_sweep_leg_execution_id = ?`, prepared.ExecutionID).Error; err != nil {
				return err
			}
			if err := tx.Exec(`
				UPDATE evm_sweep_leg_executions SET status = 'broadcast', updated_at = clock_timestamp()
				 WHERE id = ?`, prepared.ExecutionID).Error; err != nil {
				return err
			}
			return tx.Exec(strings.Replace(resolve, "%s", "", 1), prepared.ExecutionID).Error
		})
		if err != nil {
			t.Fatalf("the exact landing's resolution was refused: %v", err)
		}
		err = fixture.db.Exec(`
			UPDATE evm_sweep_reconciliation_cases SET updated_at = clock_timestamp()
			 WHERE evm_sweep_leg_execution_id = ?`, prepared.ExecutionID).Error
		if postgresCode(err) != "55000" ||
			!strings.Contains(err.Error(), "terminal EVM sweep reconciliation is immutable") {
			t.Fatalf("a resolved case changed: %v", err)
		}
	})
}

func TestAResolvedSweepCaseKeepsItsAttentionEvidenceWhole(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	escalateSweepCase(t, fixture, prepared)
	landSweep(t, fixture, prepared)
	runSweepLaneTask(t, newRecoveryWorker(t, fixture.db, fixture, &recoveryNode{}),
		"canonical-evm-sweep-reconciliation")
	if state := loadRecoveredSweep(t, fixture, prepared); state.CaseStatus != "resolved" ||
		state.Attention == nil {
		t.Fatalf("the adopted case is %+v, want resolved with its attention kept", state)
	}
	// Probed on a copy: the resolved case itself is immutable.
	testutil.MustExec(t, fixture.db, `
		CREATE TEMP TABLE attention_probe (LIKE evm_sweep_reconciliation_cases INCLUDING CONSTRAINTS)`)
	testutil.MustExec(t, fixture.db, `
		INSERT INTO attention_probe SELECT * FROM evm_sweep_reconciliation_cases
		 WHERE evm_sweep_leg_execution_id = ?`, prepared.ExecutionID)
	for _, half := range []string{
		"attention_reason_code = NULL", "attention_requested_at = NULL", "attention_reason_code = ' '",
	} {
		err := fixture.db.Exec("UPDATE attention_probe SET " + half).Error
		if postgresCode(err) != "23514" || !strings.Contains(err.Error(), "ck_evm_sweep_reconciliation_attention") {
			t.Fatalf("a resolved case with %s = %v, want the attention CHECK", half, err)
		}
	}
	if err := fixture.db.Exec(`
		UPDATE attention_probe SET attention_reason_code = NULL, attention_requested_at = NULL`).Error; err != nil {
		t.Fatalf("a resolved case with no attention at all was refused: %v", err)
	}
}

func landSweep(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
	t.Helper()
	seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")
}

// seedRevertedSweepTransaction stores what the scanner leaves after a reorg drops a transaction.
func seedRevertedSweepTransaction(t *testing.T, fixture preparedFixture, txHash string) {
	t.Helper()
	testutil.MustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, reverted_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, 'reverted', ?, 1, 'count', 1, 0, 1, 0, now(), now(), false, now(), now())`,
		uuid.New(), fixture.asset.BlockchainID, txHash, fixture.policyID)
}

// foreignSweepHash differs from ours in its last digit only.
func foreignSweepHash(hash string) string {
	last := byte('0')
	if hash[len(hash)-1] == '0' {
		last = '1'
	}
	return hash[:len(hash)-1] + string(last)
}
