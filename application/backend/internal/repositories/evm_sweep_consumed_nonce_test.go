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
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const consumedCode = "nonce_consumed_elsewhere"

type consumedLeg struct {
	Execution  string  `gorm:"column:execution_status"`
	Attention  *string `gorm:"column:attention_reason_code"`
	Allocation string  `gorm:"column:allocation_status"`
	Item       string  `gorm:"column:item_status"`
	SkipReason *string `gorm:"column:skip_reason_code"`
	Hold       string  `gorm:"column:hold_status"`
	Release    *string `gorm:"column:release_reason_code"`
	OpenCases  int64   `gorm:"column:open_cases"`
	Resolved   int64   `gorm:"column:consumed_cases"`
	LaneHeld   bool    `gorm:"column:lane_held"`
}

func loadConsumedLeg(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) consumedLeg {
	t.Helper()
	var state consumedLeg
	if err := fixture.db.Raw(`
		SELECT execution.status AS execution_status, execution.attention_reason_code,
		       allocation.status AS allocation_status, item.status AS item_status, item.skip_reason_code,
		       reservation.status AS hold_status, reservation.release_reason_code,
		       (SELECT count(*) FROM evm_sweep_reconciliation_cases AS c
		         WHERE c.evm_sweep_leg_execution_id = execution.id AND c.status <> 'resolved') AS open_cases,
		       (SELECT count(*) FROM evm_sweep_reconciliation_cases AS c
		         WHERE c.evm_sweep_leg_execution_id = execution.id AND c.resolution_code = ?) AS consumed_cases,
		       EXISTS (SELECT 1 FROM active_evm_address_lanes AS lane
		                WHERE lane.blockchain_id = allocation.blockchain_id
		                  AND lane.address = allocation.address) AS lane_held
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_nonce_allocations AS allocation ON allocation.evm_sweep_leg_execution_id = execution.id
		  JOIN evm_sweep_items AS item ON item.id = execution.evm_sweep_item_id
		  JOIN evm_sweep_fee_reservations AS reservation ON reservation.id = execution.fee_reservation_id
		 WHERE execution.id = ?`, consumedCode, prepared.ExecutionID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// The proofs recorded for the leg's nonce; read after its state, so a schema without them fails on the state.
func legProofs(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) int64 {
	t.Helper()
	return sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_nonce_consumption_proofs AS proof
		  JOIN evm_sweep_nonce_allocations AS allocation
		    ON allocation.blockchain_id = proof.blockchain_id AND allocation.address = proof.address
		   AND allocation.nonce = proof.nonce
		 WHERE allocation.evm_sweep_leg_execution_id = ?`, prepared.ExecutionID)
}

func requireReleased(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) consumedLeg {
	t.Helper()
	state := loadConsumedLeg(t, fixture, prepared)
	if state.Execution != "operator_attention" || state.Attention == nil || *state.Attention != consumedCode ||
		state.Allocation != "replaced" || state.Item != "skipped" || state.SkipReason == nil ||
		*state.SkipReason != consumedCode || state.Hold != "released" || state.Release == nil ||
		*state.Release != consumedCode || state.OpenCases != 0 || state.LaneHeld {
		t.Fatalf("the leg whose nonce was taken is %+v, want it parked, replaced, skipped and released "+
			"with its cases resolved and its address free", state)
	}
	if proofs := legProofs(t, fixture, prepared); proofs != 1 {
		t.Fatalf("released on %d proofs, want one", proofs)
	}
	return state
}

func requireHeld(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
	t.Helper()
	if state := loadConsumedLeg(t, fixture, prepared); state.Allocation == "replaced" || state.Item != "reserved" ||
		state.Hold != "active" || !state.LaneHeld {
		t.Fatalf("the leg moved without a proof at a confirmed block: %+v", state)
	}
	if proofs := legProofs(t, fixture, prepared); proofs != 0 {
		t.Fatalf("%d proofs recorded without the evidence for one", proofs)
	}
}

// A reconciliation tick as the runtime role, the role the lane has in production.
func reconcileAsRuntime(t *testing.T, fixture preparedFixture, node *recoveryNode) {
	t.Helper()
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runReconciliation(newRecoveryWorker(t, runtime, fixture, node)); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	})
}

func TestASweepLegWhoseNonceAnotherTransactionTookReleases(t *testing.T) {
	t.Parallel()
	for name, drive := range map[string]func(*testing.T) (preparedFixture, evmsweep.PreparedSweepAttempt){
		"broadcast, the node lost it": func(t *testing.T) (preparedFixture, evmsweep.PreparedSweepAttempt) {
			fixture, prepared, _ := evictionFixture(t)
			return fixture, prepared
		},
		"in reconciliation": func(t *testing.T) (preparedFixture, evmsweep.PreparedSweepAttempt) {
			fixture, prepared := driveSweepToReconciliation(t)
			time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
			return fixture, prepared
		},
		"escalated": func(t *testing.T) (preparedFixture, evmsweep.PreparedSweepAttempt) {
			fixture, prepared := driveSweepToReconciliation(t)
			escalateSweepByRefusedResends(t, fixture, prepared)
			return fixture, prepared
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared := drive(t)
			node := &recoveryNode{canonicalNonce: prepared.Nonce + 1, pending: prepared.Nonce + 1}
			// A broadcast leg is flagged at the scanner's block first; the next tick proves and releases it.
			for tick := 0; tick < 2; tick++ {
				reconcileAsRuntime(t, fixture, node)
			}
			requireReleased(t, fixture, prepared)
			if len(node.sent) != 0 {
				t.Fatalf("a leg whose nonce was taken was sent %d times", len(node.sent))
			}
			for _, read := range node.nonceReads {
				if read.BlockHash == nil || !read.RequireCanonical {
					t.Fatalf("the nonce was read at %+v, want a block by hash with requireCanonical", read)
				}
			}
			var proof struct {
				Position     int64  `gorm:"column:block_position"`
				Hash         string `gorm:"column:block_hash"`
				AccountNonce uint64 `gorm:"column:account_nonce"`
			}
			if err := fixture.db.Raw(`
				SELECT block_position, block_hash, account_nonce::bigint AS account_nonce
				  FROM evm_nonce_consumption_proofs`).Scan(&proof).Error; err != nil {
				t.Fatal(err)
			}
			if proof.Position != fixture.block.Position || proof.Hash != *fixture.block.BlockHash ||
				proof.AccountNonce != prepared.Nonce+1 {
				t.Fatalf("the proof is %+v, want the confirmed block and the node's nonce there", proof)
			}
		})
	}
}

// broadcastTwoLegTokenLeg signs and sends the token leg of a two-leg sweep whose gas top-up settled.
func broadcastTwoLegTokenLeg(t *testing.T, fixture twoLegSigningFixture) evmsweep.PreparedSweepAttempt {
	t.Helper()
	settleTwoLegGasTopUp(t, fixture)
	lease, err := fixture.store.ClaimPreparation(
		t.Context(), "consumed-token-worker", time.Minute, []uuid.UUID{fixture.asset.BlockchainID})
	if err != nil || lease.Kind != "token_transfer" {
		t.Fatalf("claim the token leg: %+v %v", lease, err)
	}
	ageTwoLegPlanEvidence(t, fixture, 10*time.Minute)
	node := &fakeERC20BalanceNode{
		chainID: big.NewInt(8453), tokenBalance: big.NewInt(2_000_000),
		nativeBalance: new(big.Int).SetUint64(1_000_000_000_000_000_000),
	}
	if _, _, err := fixture.erc20ObservationFixture.store.ObserveERC20Balances(t.Context(), fixture.item.ID,
		erc20ObservationNetwork(t, fixture.erc20ObservationFixture, "consumed-token-rpc", node)); err != nil {
		t.Fatalf("re-observe the source after its top-up settled: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedAttempt(
		t.Context(), *lease, currentReferenceNonceObservation(t, fixture, *lease, 0))
	if err != nil {
		t.Fatalf("sign the token leg: %v", err)
	}
	if err := fixture.store.BroadcastInitial(t.Context(), *prepared, 30*time.Second, time.Second,
		func(context.Context, []byte) (string, error) { return prepared.TxHash, nil }); err != nil {
		t.Fatalf("broadcast the token leg: %v", err)
	}
	time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	return *prepared
}

// The settled top-up keeps its fee; the token leg whose nonce was taken ends the plan and gives the hold back.
func TestATokenLegWhoseNonceWasTakenReleasesBesideItsSettledTopUp(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	prepared := broadcastTwoLegTokenLeg(t, fixture)
	node := &recoveryNode{canonicalNonce: prepared.Nonce + 1, pending: prepared.Nonce + 1}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for tick := 0; tick < 2; tick++ {
			if err := runReconciliation(newRecoveryWorkerOver(t, runtime, fixture.asset, fixture.resolver, node,
				recoveryRetryDelay)); err != nil {
				t.Fatalf("reconcile tick %d: %v", tick, err)
			}
		}
	})
	var plan struct {
		TopUp       string `gorm:"column:top_up"`
		Token       string `gorm:"column:token"`
		Item        string `gorm:"column:item"`
		Hold        string `gorm:"column:hold"`
		Settlements int64  `gorm:"column:settlements"`
	}
	if err := fixture.db.Raw(`
		SELECT (SELECT status FROM evm_sweep_leg_executions
		         WHERE evm_sweep_item_id = item.id AND kind = 'gas_top_up') AS top_up,
		       (SELECT status || ':' || COALESCE(attention_reason_code, '') FROM evm_sweep_leg_executions
		         WHERE evm_sweep_item_id = item.id AND kind = 'token_transfer') AS token,
		       item.status || ':' || COALESCE(item.skip_reason_code, '') AS item,
		       hold.status || ':' || COALESCE(hold.release_reason_code, '') AS hold,
		       (SELECT count(*) FROM evm_sweep_fee_settlements WHERE fee_reservation_id = hold.id) AS settlements
		  FROM evm_sweep_items AS item
		  JOIN evm_sweep_fee_reservations AS hold ON hold.evm_sweep_item_id = item.id
		 WHERE item.id = ?`, fixture.item.ID).Scan(&plan).Error; err != nil {
		t.Fatal(err)
	}
	if plan.TopUp != "settled" || plan.Token != "operator_attention:"+consumedCode ||
		plan.Item != "skipped:"+consumedCode || plan.Hold != "released:"+consumedCode || plan.Settlements != 1 {
		t.Fatalf("the plan is %+v, want the top-up settled with its fee and the rest released as consumed", plan)
	}
	if len(node.sent) != 0 {
		t.Fatalf("the token leg whose nonce was taken was sent %d times", len(node.sent))
	}
}

// A broadcast leg is read at a confirmed block only once the eviction check saw its nonce taken.
func TestABroadcastSweepLegIsNotReadForAProofUntilFlagged(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictionFixture(t)
	node := &recoveryNode{canonicalNonce: signed.Nonce() + 1, found: signed}
	reconcileAsRuntime(t, fixture, node)
	if len(node.nonceReads) != 0 {
		t.Fatalf("a broadcast leg the node still holds was read at %d blocks", len(node.nonceReads))
	}
	requireHeld(t, fixture, prepared)
}

// A stale, halted or failing checkpoint confirms nothing: a leg in reconciliation stays held, however the tick ends.
func TestASweepLegIsNotReleasedOnAnUnhealthyCheckpoint(t *testing.T) {
	t.Parallel()
	for name, fault := range map[string]string{
		"stale":   `UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE blockchain_id = ?`,
		"halted":  `UPDATE chain_sync_checkpoints SET halted_at = now(), halt_reason = 'test halt' WHERE blockchain_id = ?`,
		"failing": `UPDATE chain_sync_checkpoints SET last_error = 'node unreachable' WHERE blockchain_id = ?`,
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared := driveSweepToReconciliation(t)
			time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
			testutil.MustExec(t, fixture.db, fault, fixture.asset.BlockchainID)
			node := &recoveryNode{canonicalNonce: prepared.Nonce + 1, pending: prepared.Nonce + 1}
			testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				_ = runReconciliation(newRecoveryWorker(t, runtime, fixture, node))
			})
			requireHeld(t, fixture, prepared)
		})
	}
}

// A leg whose own bytes landed is adoption's, even while its case waits: the release never tries it.
func TestASweepLegWhoseOwnBytesLandedIsLeftToAdoption(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")
	testutil.MustExec(t, fixture.db, `
		UPDATE evm_sweep_reconciliation_cases SET next_attempt_at = clock_timestamp() + interval '1 hour',
		       updated_at = clock_timestamp()
		 WHERE evm_sweep_leg_execution_id = ?`, prepared.ExecutionID)
	reconcileAsRuntime(t, fixture, &recoveryNode{canonicalNonce: prepared.Nonce + 1, pending: prepared.Nonce + 1})
	requireHeld(t, fixture, prepared)
}

// The plan ends only with its last live leg: while a reorged top-up's nonce is free its bytes can land, so the token
// leg whose nonce was taken waits.
func TestATokenLegWaitsWhileItsTopUpIsReorged(t *testing.T) {
	t.Parallel()
	fixture := newTwoLegSigningFixture(t)
	prepared := broadcastTwoLegTokenLeg(t, fixture)
	var topUp struct {
		ExecutionID   uuid.UUID `gorm:"column:execution_id"`
		TransactionID uuid.UUID `gorm:"column:transaction_id"`
	}
	if err := fixture.db.Raw(`
		SELECT execution.id AS execution_id, landed.id AS transaction_id
		  FROM evm_sweep_leg_executions AS execution
		  JOIN evm_sweep_signed_transaction_intents AS intent ON intent.evm_sweep_leg_execution_id = execution.id
		  JOIN chain_transactions AS landed
		    ON landed.blockchain_id = execution.blockchain_id AND landed.tx_hash = intent.tx_hash
		 WHERE execution.evm_sweep_item_id = ? AND execution.kind = 'gas_top_up'`, fixture.item.ID).
		Scan(&topUp).Error; err != nil {
		t.Fatal(err)
	}
	// The reorg fences the swept asset's account too, which a token that never posted has not opened yet.
	createOutboundAccount(t, fixture.db, fixture.asset, fixture.asset.TokenAssetID)
	reorgSweepTransaction(t, sweepReorgFixture{db: fixture.db, transactionID: topUp.TransactionID})
	assertSweepExecutionStatus(t, fixture.db, topUp.ExecutionID, "reorg_pending")

	signed, _ := signedTopUp(t, fixture, topUp.ExecutionID)
	node := &recoveryNode{canonicalNonce: prepared.Nonce + 1, pending: prepared.Nonce + 1,
		noncesFor: map[common.Address]uint64{common.HexToAddress(sweepTreasuryAddress): signed.Nonce()}}
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		for tick := 0; tick < 2; tick++ {
			if err := runReconciliation(newRecoveryWorkerOver(t, runtime, fixture.asset, fixture.resolver, node,
				recoveryRetryDelay)); err != nil {
				t.Fatalf("reconcile tick %d: %v", tick, err)
			}
		}
	})
	if held := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_items AS item
		  JOIN evm_sweep_fee_reservations AS hold ON hold.evm_sweep_item_id = item.id
		 WHERE item.id = ? AND item.status = 'reserved' AND hold.status = 'active'`, fixture.item.ID); held != 1 {
		t.Fatal("the plan ended while its top-up was still disputed")
	}
}

// A node that cannot read the nonce at the confirmed block fails the tick, so task health shows it.
func TestAnUnreadableConfirmedNonceFailsTheSweepTick(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	node := &recoveryNode{pending: prepared.Nonce + 1, nonceErr: errors.New("header not found")}
	var failed *evmsweep.SweepWorkerNodeError
	if err := runReconciliation(newRecoveryWorker(t, fixture.db, fixture, node)); !errors.As(err, &failed) {
		t.Fatalf("reconcile over a node that cannot read the confirmed nonce = %v, want its node error", err)
	}
	requireHeld(t, fixture, prepared)
}

// A reconciliation a worker holds is not stranded: the leg is released once that worker lets its case go.
func TestASweepLegWaitsForItsRunningReconciliation(t *testing.T) {
	t.Parallel()
	fixture, prepared := driveSweepToReconciliation(t)
	time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	lease := claimSweepReconciliationLease(t, fixture)
	node := &recoveryNode{canonicalNonce: prepared.Nonce + 1, pending: prepared.Nonce + 1}
	reconcileAsRuntime(t, fixture, node)
	requireHeld(t, fixture, prepared)
	if running := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM evm_sweep_reconciliation_cases
		 WHERE evm_sweep_leg_execution_id = ? AND status = 'running'`, prepared.ExecutionID); running != 1 {
		t.Fatalf("%d running cases, want the claimed one still running", running)
	}

	if _, err := fixture.store.RetrySweepReconciliation(t.Context(), lease, recoveryRetryDelay,
		"reconciliation_nonce_ahead"); err != nil {
		t.Fatalf("let the case go: %v", err)
	}
	time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	reconcileAsRuntime(t, fixture, node)
	requireReleased(t, fixture, prepared)
}

// deepenSweepConfirmations appends canonical blocks through tip and asks for required confirmations.
func deepenSweepConfirmations(t *testing.T, fixture preparedFixture, required, tip int64) map[int64]common.Hash {
	t.Helper()
	hashes := map[int64]common.Hash{fixture.block.Position: common.HexToHash(*fixture.block.BlockHash)}
	for position := fixture.block.Position + 1; position <= tip; position++ {
		hashes[position] = common.HexToHash(fmt.Sprintf("0x%064x", 0xc0de0000+position))
	}
	for position := fixture.block.Position + 1; position <= tip; position++ {
		if sweepScalar(t, fixture.db, `SELECT count(*) FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
			fixture.asset.BlockchainID, position) > 0 {
			continue
		}
		testutil.MustExec(t, fixture.db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, status, finality)
			VALUES (?, ?, ?, ?, ?, 'canonical', 'provisional')`, uuid.New(), fixture.asset.BlockchainID, position,
			strings.ToLower(hashes[position].Hex()), strings.ToLower(hashes[position-1].Hex()))
	}
	policyID := uuid.New()
	testutil.MustExec(t, fixture.db, `
		INSERT INTO confirmation_policies (
			id, blockchain_id, version, mode, required_confirmation_count,
			created_by, change_reason, activated_at, created_at)
		SELECT ?, ?, max(version) + 1, 'count', ?, 'consumed-nonce-test', 'deeper confirmations', now(), now()
		  FROM confirmation_policies WHERE blockchain_id = ?`,
		policyID, fixture.asset.BlockchainID, required, fixture.asset.BlockchainID)
	testutil.MustExec(t, fixture.db, `
		UPDATE confirmation_policy_heads AS head
		   SET policy_id = policy.id, policy_version = policy.version,
		       activated_at = clock_timestamp(), updated_at = clock_timestamp()
		  FROM confirmation_policies AS policy
		 WHERE policy.id = ? AND head.blockchain_id = policy.blockchain_id`, policyID)
	testutil.MustExec(t, fixture.db, `
		UPDATE chain_sync_checkpoints AS checkpoint
		   SET next_position = ? + 1, last_block_id = block.id, last_block_hash = block.block_hash,
		       updated_at = clock_timestamp()
		  FROM chain_blocks AS block
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND block.blockchain_id = checkpoint.blockchain_id AND block.position = ?
		   AND block.status = 'canonical'`, tip, fixture.asset.BlockchainID, tip)
	return hashes
}

// Taken at the scanner's tip is not taken at a confirmed block: the flag goes up, nothing is released.
func TestANonceTakenOnlyAboveTheConfirmedBlockReleasesNothing(t *testing.T) {
	t.Parallel()
	fixture, prepared, _ := evictionFixture(t)
	hashes := deepenSweepConfirmations(t, fixture, 2, fixture.block.Position+1)
	node := &recoveryNode{noncesAt: map[common.Hash]uint64{
		hashes[fixture.block.Position]:   prepared.Nonce,
		hashes[fixture.block.Position+1]: prepared.Nonce + 1,
	}}
	reconcileAsRuntime(t, fixture, node)
	requireHeld(t, fixture, prepared)
	if flags := loadLegFlags(t, fixture, prepared); len(flags) != 1 || flags[0].Reason != consumedCode {
		t.Fatalf("flags %+v, want the consumed-nonce flag raised at the tip", flags)
	}

	// One more block buries the consumer: the next tick proves it and releases, closing the flag.
	hashes = deepenSweepConfirmations(t, fixture, 2, fixture.block.Position+2)
	node.noncesAt[hashes[fixture.block.Position+2]] = prepared.Nonce + 1
	reconcileAsRuntime(t, fixture, node)
	if state := requireReleased(t, fixture, prepared); state.Resolved != 1 {
		t.Fatalf("the flag beside the leg was not resolved as consumed: %+v", state)
	}
}

func TestASweepLegIsNotReleasedWithoutItsProof(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		prepare func(*testing.T, preparedFixture, evmsweep.PreparedSweepAttempt)
		nonce   func(evmsweep.PreparedSweepAttempt) uint64
	}{
		"the nonce is still ours": {nonce: func(prepared evmsweep.PreparedSweepAttempt) uint64 {
			return prepared.Nonce
		}},
		"our own bytes landed": {
			prepare: func(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt) {
				seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")
			},
			nonce: func(prepared evmsweep.PreparedSweepAttempt) uint64 { return prepared.Nonce + 1 },
		},
		"the scanner is stale": {
			prepare: func(t *testing.T, fixture preparedFixture, _ evmsweep.PreparedSweepAttempt) {
				testutil.MustExec(t, fixture.db, `
					UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE blockchain_id = ?`,
					fixture.asset.BlockchainID)
			},
			nonce: func(prepared evmsweep.PreparedSweepAttempt) uint64 { return prepared.Nonce + 1 },
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared, _ := evictionFixture(t)
			if tc.prepare != nil {
				tc.prepare(t, fixture, prepared)
			}
			reconcileAsRuntime(t, fixture, &recoveryNode{canonicalNonce: tc.nonce(prepared)})
			requireHeld(t, fixture, prepared)
		})
	}
}

// Released, the address plans again from its recorded balances in the next session.
func TestAReleasedSweepLegPlansAgain(t *testing.T) {
	t.Parallel()
	fixture, prepared, _ := evictionFixture(t)
	node := &recoveryNode{canonicalNonce: prepared.Nonce + 1}
	for tick := 0; tick < 2; tick++ {
		reconcileAsRuntime(t, fixture, node)
	}
	requireReleased(t, fixture, prepared)

	planning, err := evmsweep.NewStore(fixture.db, sweepPolicySet(t, fixture.asset))
	if err != nil {
		t.Fatal(err)
	}
	networks := []uuid.UUID{fixture.asset.BlockchainID}
	if completed, err := planning.CompleteFinishedSessions(t.Context(), networks); err != nil || completed != 1 {
		t.Fatalf("completed %d sessions (err=%v), want the released one", completed, err)
	}
	if err := planning.QueueDueEVMSessions(t.Context(), "consumed-nonce-lane", networks); err != nil {
		t.Fatalf("open the next session: %v", err)
	}
	planSweepSession(t, planning, fixture.asset, "consumed-nonce-planner")
	if queued := sweepQueuedWalletsSince(t, fixture.db, fixture.item.SessionID); !queued[fixture.wallet.ID] {
		t.Fatalf("the released wallet is not planned again (queued %v)", queued)
	}
}

// The schema keeps each release step to its proof.
func TestTheSchemaReleasesATakenNonceOnlyOnItsProof(t *testing.T) {
	t.Parallel()
	const replace = `
		UPDATE evm_sweep_nonce_allocations
		   SET status = 'replaced', terminal_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE evm_sweep_leg_execution_id = ?`
	proveAt := func(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt,
		position int64, accountNonce uint64) error {
		return fixture.db.Exec(`
			INSERT INTO evm_nonce_consumption_proofs (
				blockchain_id, address, nonce, block_id, block_position, block_hash,
				account_nonce, provider, observed_by)
			SELECT allocation.blockchain_id, allocation.address, allocation.nonce, block.id, block.position,
			       block.block_hash, ?, 'probe', 'probe'
			  FROM evm_sweep_nonce_allocations AS allocation
			  JOIN chain_blocks AS block
			    ON block.blockchain_id = allocation.blockchain_id AND block.position = ?
			   AND block.status = 'canonical'
			 WHERE allocation.evm_sweep_leg_execution_id = ?`, accountNonce, position, prepared.ExecutionID).Error
	}
	prove := func(t *testing.T, fixture preparedFixture, prepared evmsweep.PreparedSweepAttempt, accountNonce uint64) error {
		return proveAt(t, fixture, prepared, fixture.block.Position, accountNonce)
	}
	const replacedRefusal = "an EVM sweep nonce allocation is replaced only on proof that another transaction took its nonce"

	t.Run("no proof", func(t *testing.T) {
		fixture, prepared, _ := evictionFixture(t)
		testutil.RequireRefusal(t, fixture.db.Exec(replace, prepared.ExecutionID).Error, "55000",
			replacedRefusal, "replace an allocation with no proof")
	})
	t.Run("a proof that does not reach the nonce", func(t *testing.T) {
		fixture, prepared, _ := evictionFixture(t)
		testutil.RequireRefusal(t, prove(t, fixture, prepared, prepared.Nonce), "23514",
			"ck_evm_nonce_consumption_proofs_nonce", "prove a nonce with itself")
	})
	t.Run("a proof above the confirmed block", func(t *testing.T) {
		fixture, prepared, _ := evictionFixture(t)
		deepenSweepConfirmations(t, fixture, 2, fixture.block.Position+1)
		testutil.RequireRefusal(t, proveAt(t, fixture, prepared, fixture.block.Position+1, prepared.Nonce+1), "23514",
			"a nonce is proven consumed only at a canonical block the chain has confirmed", "prove at the tip")
	})
	t.Run("a proof at an orphaned block", func(t *testing.T) {
		fixture, prepared, _ := evictionFixture(t)
		deepenSweepConfirmations(t, fixture, 1, fixture.block.Position+1)
		testutil.MustExec(t, fixture.db, `
			UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = ?`,
			fixture.asset.BlockchainID, fixture.block.Position+1)
		err := fixture.db.Exec(`
			INSERT INTO evm_nonce_consumption_proofs (
				blockchain_id, address, nonce, block_id, block_position, block_hash,
				account_nonce, provider, observed_by)
			SELECT allocation.blockchain_id, allocation.address, allocation.nonce, block.id, block.position,
			       block.block_hash, allocation.nonce + 1, 'probe', 'probe'
			  FROM evm_sweep_nonce_allocations AS allocation
			  JOIN chain_blocks AS block
			    ON block.blockchain_id = allocation.blockchain_id AND block.position = ?
			 WHERE allocation.evm_sweep_leg_execution_id = ?`, fixture.block.Position+1, prepared.ExecutionID).Error
		testutil.RequireRefusal(t, err, "23514",
			"a nonce is proven consumed only at a canonical block the chain has confirmed", "prove at an orphan")
	})
	t.Run("proven, but our own bytes landed", func(t *testing.T) {
		fixture, prepared, _ := evictionFixture(t)
		if err := prove(t, fixture, prepared, prepared.Nonce+1); err != nil {
			t.Fatal(err)
		}
		seedSweepCanonicalTransaction(t, fixture, prepared.TxHash, "detected")
		testutil.RequireRefusal(t, fixture.db.Exec(replace, prepared.ExecutionID).Error, "55000",
			replacedRefusal, "replace an allocation whose bytes landed")
	})
	t.Run("proven at a block since orphaned", func(t *testing.T) {
		fixture, prepared, _ := evictionFixture(t)
		deepenSweepConfirmations(t, fixture, 1, fixture.block.Position+1)
		if err := proveAt(t, fixture, prepared, fixture.block.Position+1, prepared.Nonce+1); err != nil {
			t.Fatal(err)
		}
		testutil.MustExec(t, fixture.db, `
			UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = ?`,
			fixture.asset.BlockchainID, fixture.block.Position+1)
		testutil.RequireRefusal(t, fixture.db.Exec(replace, prepared.ExecutionID).Error, "55000",
			replacedRefusal, "replace an allocation on an orphaned proof")
	})
	t.Run("proof evidence never changes", func(t *testing.T) {
		fixture, prepared, _ := evictionFixture(t)
		if err := prove(t, fixture, prepared, prepared.Nonce+1); err != nil {
			t.Fatal(err)
		}
		testutil.RequireRefusal(t, fixture.db.Exec(
			`UPDATE evm_nonce_consumption_proofs SET account_nonce = account_nonce + 1`).Error, "55000",
			"a nonce consumption proof is evidence and never changes", "rewrite a proof")
	})
	t.Run("an item skipped as consumed with its leg still broadcast", func(t *testing.T) {
		fixture, _, _ := evictionFixture(t)
		testutil.RequireRefusal(t, fixture.db.Exec(`
			UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = ?, updated_at = clock_timestamp()
			 WHERE id = ?`, consumedCode, fixture.item.ID).Error, "55000",
			"may only be skipped once", "skip an item whose leg is live")
	})
	t.Run("a case resolved as consumed with its leg still live", func(t *testing.T) {
		fixture, prepared := driveSweepToReconciliation(t)
		err := fixture.db.Exec(`
			UPDATE evm_sweep_reconciliation_cases
			   SET status = 'resolved', resolution_code = ?, resolution_actor_id = 'probe',
			       resolved_at = clock_timestamp(), next_attempt_at = NULL, updated_at = clock_timestamp()
			 WHERE evm_sweep_leg_execution_id = ?`, consumedCode, prepared.ExecutionID).Error
		testutil.RequireRefusal(t, err, "23514", "invalid EVM sweep reconciliation status transition",
			"resolve a live leg's case as consumed")
	})
	t.Run("a case resolved as consumed beside a leg parked without its proof", func(t *testing.T) {
		fixture, prepared := driveSweepToReconciliation(t)
		testutil.MustExec(t, fixture.db, `
			UPDATE evm_sweep_leg_executions
			   SET status = 'operator_attention', attention_reason_code = ?, attention_requested_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = ?`, consumedCode, prepared.ExecutionID)
		err := fixture.db.Exec(`
			UPDATE evm_sweep_reconciliation_cases
			   SET status = 'resolved', resolution_code = ?, resolution_actor_id = 'probe',
			       resolved_at = clock_timestamp(), next_attempt_at = NULL, updated_at = clock_timestamp()
			 WHERE evm_sweep_leg_execution_id = ?`, consumedCode, prepared.ExecutionID).Error
		testutil.RequireRefusal(t, err, "23514", "invalid EVM sweep reconciliation status transition",
			"resolve as consumed beside an unproven park")
	})
	t.Run("proven, and every step in order", func(t *testing.T) {
		fixture, prepared, _ := evictionFixture(t)
		if err := prove(t, fixture, prepared, prepared.Nonce+1); err != nil {
			t.Fatal(err)
		}
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			for _, statement := range []string{
				`UPDATE evm_sweep_leg_executions SET status = 'operator_attention', attention_reason_code = '` +
					consumedCode + `', attention_requested_at = clock_timestamp(), updated_at = clock_timestamp()
				  WHERE id = @execution`,
				`UPDATE evm_sweep_nonce_allocations SET status = 'replaced', terminal_at = clock_timestamp(),
				        updated_at = clock_timestamp() WHERE evm_sweep_leg_execution_id = @execution`,
				`UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = '` + consumedCode + `',
				        updated_at = clock_timestamp() WHERE id = @item`,
				`WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
				 UPDATE evm_sweep_fee_reservations SET status = 'released', release_reason_code = '` + consumedCode + `',
				        released_by = 'probe', terminal_at = db_time.now, updated_at = db_time.now
				   FROM db_time WHERE evm_sweep_item_id = @item`,
			} {
				if err := tx.Exec(statement, map[string]any{
					"execution": prepared.ExecutionID, "item": fixture.item.ID}).Error; err != nil {
					return err
				}
			}
			return nil
		})
		if err != nil {
			t.Fatalf("the proven release was refused: %v", err)
		}
		if state := loadConsumedLeg(t, fixture, prepared); state.Item != string(models.EVMSweepItemStatusSkipped) {
			t.Fatalf("the proven release left %+v", state)
		}
	})
}
