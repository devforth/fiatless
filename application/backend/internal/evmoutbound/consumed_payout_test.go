package evmoutbound

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/apiauth"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/routes/publicapi"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const consumedPayoutReason = "the treasury key sent a manual transfer with this nonce"

// consumedNonceNode is a node whose treasury nonce another transaction took: past the payout's, pending and mined.
func consumedNonceNode(signed *types.Transaction) *fakeOutboundNode {
	node := evictionNode(signed)
	node.nonce, node.canonicalNonce = signed.Nonce()+1, signed.Nonce()+1
	return node
}

// confirmPayoutChain asks for required confirmations and extends the canonical chain through tip.
func confirmPayoutChain(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, required, tip int64) map[int64]common.Hash {
	t.Helper()
	hashes := map[int64]common.Hash{0: common.HexToHash("0x" + strings.Repeat("1", 64))}
	for position := int64(1); position <= tip; position++ {
		hashes[position] = common.HexToHash(fmt.Sprintf("0x%064x", 0xbeef0000+position))
		var stored int64
		if err := db.Raw(`SELECT count(*) FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
			blockchainID, position).Scan(&stored).Error; err != nil {
			t.Fatal(err)
		}
		if stored > 0 {
			continue
		}
		testutil.MustExec(t, db, `
			INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, status, block_time)
			VALUES (?, ?, ?, ?, ?, 'canonical', now())`, uuid.New(), blockchainID, position,
			strings.ToLower(hashes[position].Hex()), strings.ToLower(hashes[position-1].Hex()))
	}
	policyID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO confirmation_policies (
			id, blockchain_id, version, required_confirmation_count,
			created_by, change_reason, activated_at, created_at)
		SELECT ?, ?, COALESCE(max(version), 0) + 1, ?, 'consumed-payout-test', 'confirmation depth',
		       now(), now()
		  FROM confirmation_policies WHERE blockchain_id = ?`, policyID, blockchainID, required, blockchainID)
	testutil.MustExec(t, db, `
		INSERT INTO confirmation_policy_heads (blockchain_id, policy_id, policy_version)
		SELECT blockchain_id, id, version FROM confirmation_policies WHERE id = ?
		ON CONFLICT (blockchain_id) DO UPDATE
		   SET policy_id = EXCLUDED.policy_id, policy_version = EXCLUDED.policy_version`, policyID)
	testutil.MustExec(t, db, `
		UPDATE chain_sync_checkpoints AS checkpoint
		   SET next_position = ? + 1, last_block_id = block.id, last_block_hash = block.block_hash,
		       updated_at = clock_timestamp()
		  FROM chain_blocks AS block
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = 'live:evm:canonical:v1'
		   AND block.blockchain_id = checkpoint.blockchain_id AND block.position = ?
		   AND block.status = 'canonical'`, tip, blockchainID, tip)
	return hashes
}

// A proof is read at the confirmed block and counts once that block is below the followed reorg depth: grow the chain
// (count 1) until the tip's block has sunk.
func sinkProofs(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) map[int64]common.Hash {
	t.Helper()
	var tip int64
	if err := db.Raw(`SELECT next_position - 1 FROM chain_sync_checkpoints
		WHERE blockchain_id = ? AND stream = 'live:evm:canonical:v1'`, blockchainID).Scan(&tip).Error; err != nil {
		t.Fatal(err)
	}
	return confirmPayoutChain(t, db, blockchainID, 1, tip+testReorgDepth)
}

type payoutProof struct {
	Position     int64  `gorm:"column:block_position"`
	Hash         string `gorm:"column:block_hash"`
	AccountNonce uint64 `gorm:"column:account_nonce"`
	Provider     string `gorm:"column:provider"`
}

func loadPayoutProofs(t *testing.T, db *gorm.DB, prepared PreparedSignedAttempt) []payoutProof {
	t.Helper()
	var proofs []payoutProof
	if err := db.Raw(`
		SELECT proof.block_position, proof.block_hash, proof.account_nonce::bigint AS account_nonce, proof.provider
		  FROM evm_nonce_consumption_proofs AS proof
		  JOIN evm_nonce_allocations AS allocation
		    ON allocation.blockchain_id = proof.blockchain_id AND allocation.address = proof.address
		   AND allocation.nonce = proof.nonce
		 WHERE allocation.withdrawal_id = ?
		 ORDER BY proof.block_position`, prepared.WithdrawalID).Scan(&proofs).Error; err != nil {
		t.Fatal(err)
	}
	return proofs
}

type stuckPayout struct {
	fixture  preparationFixture
	prepared PreparedSignedAttempt
	// Ticks until the proof: a broadcast payout is flagged at the scanner's block first.
	ticks int
	// The eviction check reads its nonce at the scanner's block on every tick.
	evicted bool
}

func stuckPayouts() map[string]func(*testing.T) stuckPayout {
	return map[string]func(*testing.T) stuckPayout{
		"broadcast, the node lost it": func(t *testing.T) stuckPayout {
			fixture, prepared, _ := evictedPayoutFixture(t)
			return stuckPayout{fixture: fixture, prepared: prepared, ticks: 2, evicted: true}
		},
		"in reconciliation": func(t *testing.T) stuckPayout {
			fixture := seedReconciliationFixture(t)
			return stuckPayout{fixture: fixture.preparationFixture, prepared: fixture.prepared, ticks: 1}
		},
		"escalated": func(t *testing.T) stuckPayout {
			fixture := seedReconciliationFixture(t)
			escalateByRefusedResends(t, fixture)
			return stuckPayout{fixture: fixture.preparationFixture, prepared: fixture.prepared, ticks: 1, evicted: true}
		},
	}
}

// reconcilePayouts runs the reconciliation task as the runtime role, as it runs in production.
func reconcilePayouts(t *testing.T, fixture preparationFixture, node NodeRPC, ticks int) {
	t.Helper()
	asRuntime(t, fixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		worker.retryDelay = time.Microsecond
		for tick := range ticks {
			if err := worker.ReconcileNext(t.Context()); err != nil {
				t.Fatalf("reconcile tick %d: %v", tick, err)
			}
		}
	})
}

// The task proves another transaction took the nonce at a confirmed block and records it; the payout moves nothing.
func TestAStuckPayoutsTakenNonceIsProvenAndNothingMoves(t *testing.T) {
	t.Parallel()
	for name, drive := range stuckPayouts() {
		t.Run(name, func(t *testing.T) {
			stuck := drive(t)
			hashes := confirmPayoutChain(t, stuck.fixture.db, stuck.fixture.blockchainID, 1, testReorgDepth)
			before := loadPayoutLane(t, stuck.fixture.db, stuck.prepared.WithdrawalID)
			node := consumedNonceNode(reconciliationTestTransaction(t, stuck.prepared.SignedTransactionBytes()))
			reconcilePayouts(t, stuck.fixture, node, stuck.ticks)

			proofs := loadPayoutProofs(t, stuck.fixture.db, stuck.prepared)
			if len(proofs) != 1 || proofs[0].Position != 1 || proofs[0].Hash != strings.ToLower(hashes[1].Hex()) ||
				proofs[0].AccountNonce != node.canonicalNonce || proofs[0].Provider != preparationProviderID {
				t.Fatalf("proofs %+v, want one at the confirmed block with the node's nonce there", proofs)
			}
			for _, read := range node.nonceReads {
				if read.BlockHash == nil || !read.RequireCanonical {
					t.Fatalf("the nonce was read at %+v, want a block by hash with requireCanonical", read)
				}
			}
			after := loadPayoutLane(t, stuck.fixture.db, stuck.prepared.WithdrawalID)
			if after != before || after.ActiveHolds != 2 || len(node.sent) != 0 {
				t.Fatalf("a proof moved the payout from %+v to %+v (sent %d)", before, after, len(node.sent))
			}
			// Proven at the confirmed block: the next tick does not ask the node again there.
			if !stuck.evicted {
				reads := len(node.nonceReads)
				reconcilePayouts(t, stuck.fixture, node, 1)
				if len(node.nonceReads) != reads {
					t.Fatalf("a proven payout was read again at %d more blocks", len(node.nonceReads)-reads)
				}
			}
		})
	}
}

// Taken at the scanner's tip is not taken at a confirmed block: flagged, not proven, until the block is buried.
func TestAPayoutsNonceTakenAboveTheConfirmedBlockIsNotProven(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictedPayoutFixture(t)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 2, 1)
	node := evictionNode(signed)
	node.noncesAt = map[common.Hash]uint64{hashes[0]: signed.Nonce(), hashes[1]: signed.Nonce() + 1}
	reconcilePayouts(t, fixture, node, 2)
	if flags := loadPayoutFlags(t, fixture.db, prepared.WithdrawalID); len(flags) != 1 ||
		flags[0].Reason != consumedPayoutCode {
		t.Fatalf("flags %+v, want the consumed-nonce flag raised at the tip", flags)
	}
	if proofs := loadPayoutProofs(t, fixture.db, prepared); len(proofs) != 0 {
		t.Fatalf("proven above the confirmed block: %+v", proofs)
	}

	hashes = confirmPayoutChain(t, fixture.db, fixture.blockchainID, 2, 2)
	node.noncesAt[hashes[2]] = signed.Nonce() + 1
	reconcilePayouts(t, fixture, node, 1)
	if proofs := loadPayoutProofs(t, fixture.db, prepared); len(proofs) != 1 || proofs[0].Position != 1 {
		t.Fatalf("proofs %+v, want one at the newly confirmed block", proofs)
	}
}

// A broadcast payout is read at a confirmed block only once the eviction check saw its nonce taken.
func TestABroadcastPayoutIsNotReadForAProofUntilFlagged(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictedPayoutFixture(t)
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
	node := consumedNonceNode(signed)
	node.found, node.pending = signed, true
	reconcilePayouts(t, fixture, node, 2)
	if len(node.nonceReads) != 0 || len(loadPayoutProofs(t, fixture.db, prepared)) != 0 {
		t.Fatalf("a broadcast payout the node still holds was read at %d blocks", len(node.nonceReads))
	}
}

// A node that cannot read the nonce at the confirmed block fails the tick, so task health shows it.
func TestAnUnreadableConfirmedNonceFailsThePayoutTick(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
	node := consumedNonceNode(reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes()))
	node.nonceErr = errors.New("header not found")
	var request *nodeRequestError
	if err := recoveryWorker(t, fixture.store, fixture.blockchainID, node).ReconcileNext(t.Context()); !errors.As(err,
		&request) {
		t.Fatalf("reconcile over a node that cannot read the confirmed nonce = %v, want its request error", err)
	}
	if proofs := loadPayoutProofs(t, fixture.db, fixture.prepared); len(proofs) != 0 {
		t.Fatalf("proven without an answer: %+v", proofs)
	}
}

func TestAPayoutsNonceIsNotProvenWithoutItsEvidence(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		prepare func(*testing.T, reconciliationFixture)
		nonce   func(*types.Transaction) uint64
	}{
		"the nonce is still ours": {nonce: func(signed *types.Transaction) uint64 { return signed.Nonce() }},
		"our own bytes landed": {
			prepare: func(t *testing.T, fixture reconciliationFixture) {
				landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, fixture.prepared.TxHash, "detected")
			},
			nonce: func(signed *types.Transaction) uint64 { return signed.Nonce() + 1 },
		},
		"our own bytes landed while the case waits": {
			prepare: func(t *testing.T, fixture reconciliationFixture) {
				landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, fixture.prepared.TxHash, "detected")
				testutil.MustExec(t, fixture.db, `
					UPDATE outbound_reconciliation_cases
					   SET next_attempt_at = clock_timestamp() + interval '1 hour', updated_at = clock_timestamp()
					 WHERE id = ?`, fixture.caseID)
			},
			nonce: func(signed *types.Transaction) uint64 { return signed.Nonce() + 1 },
		},
		"the scanner is stale": {
			prepare: func(t *testing.T, fixture reconciliationFixture) {
				testutil.MustExec(t, fixture.db, `
					UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE blockchain_id = ?`,
					fixture.blockchainID)
			},
			nonce: func(signed *types.Transaction) uint64 { return signed.Nonce() + 1 },
		},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedReconciliationFixture(t)
			if tc.prepare != nil {
				tc.prepare(t, fixture)
			}
			confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
			signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
			node := evictionNode(signed)
			node.canonicalNonce = tc.nonce(signed)
			reconcilePayouts(t, fixture.preparationFixture, node, 1)
			if proofs := loadPayoutProofs(t, fixture.db, fixture.prepared); len(proofs) != 0 {
				t.Fatalf("proven without its evidence: %+v", proofs)
			}
		})
	}
}

// consumedPayoutConsoleAudit is the row the console's door writes as fiatless_admin before it calls.
func consumedPayoutConsoleAudit(
	t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, reason string, attested bool,
) uuid.UUID {
	t.Helper()
	return consoleAuditRow(t, db, "admin_console.withdrawals.fail_consumed_nonce", withdrawalID, reason, attested, 0)
}

func consoleAuditRow(
	t *testing.T, db *gorm.DB, action string, withdrawalID uuid.UUID, reason string, attested bool, age time.Duration,
) uuid.UUID {
	t.Helper()
	id := uuid.New()
	insert := func(writer *gorm.DB) {
		testutil.MustExec(t, writer, `
			INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, after_state, occurred_at)
			VALUES (?, 'admin_user', 'owner@example.test', ?, 'withdrawal', ?,
			        jsonb_build_object('reason', ?::text, 'consumer_is_not_this_payout', ?::boolean),
			        clock_timestamp() - (? * INTERVAL '1 microsecond'))`,
			id, action, withdrawalID.String(), reason, attested, age.Microseconds())
	}
	// The console's role gets the database's clock whatever it sends, so an older row is the owner's.
	if age != 0 {
		insert(db)
		return id
	}
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, insert)
	return id
}

func failConsumedPayoutAsRuntime(
	t *testing.T, db *gorm.DB, request ops.FailConsumedPayoutRequest,
) (ops.FailedConsumedPayout, error) {
	t.Helper()
	var (
		failed ops.FailedConsumedPayout
		err    error
	)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		failed, err = ops.FailConsumedPayout(t.Context(), runtime, request)
	})
	return failed, err
}

func consumedPayoutRequest(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) ops.FailConsumedPayoutRequest {
	t.Helper()
	return ops.FailConsumedPayoutRequest{
		WithdrawalID: withdrawalID, Reason: consumedPayoutReason, ConsumerIsNotThisPayout: true,
		ConsoleAuditEventID: consumedPayoutConsoleAudit(t, db, withdrawalID, consumedPayoutReason, true),
		Operator:            "operator:console",
	}
}

type failedPayout struct {
	Withdrawal     string  `gorm:"column:withdrawal_status"`
	FailureCode    *string `gorm:"column:failure_code"`
	Allocation     string  `gorm:"column:allocation_status"`
	ActiveHolds    int64   `gorm:"column:active_holds"`
	ReleasedHolds  int64   `gorm:"column:released_holds"`
	OpenCases      int64   `gorm:"column:open_cases"`
	CancelledCases int64   `gorm:"column:cancelled_cases"`
	FailedEvents   int64   `gorm:"column:failed_events"`
	AuditActor     *string `gorm:"column:audit_actor"`
}

func loadFailedPayout(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID) failedPayout {
	t.Helper()
	var state failedPayout
	if err := db.Raw(`
		SELECT withdrawal.status AS withdrawal_status, withdrawal.failure_code,
		       allocation.status AS allocation_status,
		       (SELECT count(*) FROM withdrawal_reservations AS hold
		         WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'active') AS active_holds,
		       (SELECT count(*) FROM withdrawal_reservations AS hold
		         WHERE hold.withdrawal_id = withdrawal.id AND hold.status = 'released'
		           AND hold.release_reason_code = ? AND hold.released_by = 'owner@example.test') AS released_holds,
		       (SELECT count(*) FROM outbound_reconciliation_cases AS c
		         WHERE c.withdrawal_id = withdrawal.id AND c.status NOT IN ('resolved','cancelled')) AS open_cases,
		       (SELECT count(*) FROM outbound_reconciliation_cases AS c
		          JOIN audit_events AS audit ON audit.id = c.resolution_audit_event_id
		         WHERE c.withdrawal_id = withdrawal.id AND c.status = 'cancelled' AND c.resolution_code = ?
		           AND audit.action = 'withdrawal.failed_on_consumed_nonce') AS cancelled_cases,
		       (SELECT count(*) FROM outbox_events AS event
		         WHERE event.aggregate_id = withdrawal.id::text AND event.event_type = 'payout.failed') AS failed_events,
		       (SELECT audit.actor_id FROM audit_events AS audit
		         WHERE audit.action = 'withdrawal.failed_on_consumed_nonce'
		           AND audit.target_id = withdrawal.id::text) AS audit_actor
		  FROM withdrawals AS withdrawal
		  JOIN evm_nonce_allocations AS allocation ON allocation.withdrawal_id = withdrawal.id
		 WHERE withdrawal.id = ?`, ops.ConsumedPayoutCode, ops.ConsumedPayoutCode, withdrawalID).
		Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

func requirePayoutUntouched(t *testing.T, db *gorm.DB, stuck stuckPayout, before payoutLane) {
	t.Helper()
	if after := loadPayoutLane(t, db, stuck.prepared.WithdrawalID); after != before || after.ActiveHolds != 2 {
		t.Fatalf("a refused door moved the payout from %+v to %+v", before, after)
	}
}

// The door reports the proof it acted on: the newest one whose block has sunk below the followed reorg depth.
func TestTheDoorReportsTheProofItActedOn(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	reconcilePayouts(t, fixture.preparationFixture, consumedNonceNode(signed), 1)
	// Two blocks on, a second proof at the new confirmed block, which a followed reorg can still take.
	tip := int64(testReorgDepth + 2)
	hashes := confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, tip)
	var block struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := fixture.db.Raw(`SELECT id FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
		fixture.blockchainID, tip).Scan(&block).Error; err != nil {
		t.Fatal(err)
	}
	if err := RecordNonceConsumption(fixture.db, ConsumedNonceCheck{
		BlockchainID: fixture.blockchainID, Address: fixture.signerAddress, Nonce: fmt.Sprint(signed.Nonce()),
		BlockID: block.ID, BlockPosition: tip, BlockHash: strings.ToLower(hashes[tip].Hex()), ReorgDepth: testReorgDepth,
	}, signed.Nonce()+1, preparationProviderID, "probe"); err != nil {
		t.Fatal(err)
	}
	failed, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
		fixture.prepared.WithdrawalID))
	if err != nil || failed.ProofBlockPosition != 1 || failed.ProofBlockHash != strings.ToLower(hashes[1].Hex()) {
		t.Fatalf("the door answered %+v (%v), want the proof at block 1, the newest below the depth", failed, err)
	}
}

// A person's attestation and the proof together fail the payout and give both holds back, as the runtime role.
func TestTheDoorFailsAProvenPayoutAndReleasesBothHolds(t *testing.T) {
	t.Parallel()
	for name, drive := range stuckPayouts() {
		t.Run(name, func(t *testing.T) {
			stuck := drive(t)
			confirmPayoutChain(t, stuck.fixture.db, stuck.fixture.blockchainID, 1, testReorgDepth)
			signed := reconciliationTestTransaction(t, stuck.prepared.SignedTransactionBytes())
			node := consumedNonceNode(signed)
			reconcilePayouts(t, stuck.fixture, node, stuck.ticks)
			sinkProofs(t, stuck.fixture.db, stuck.fixture.blockchainID)

			request := consumedPayoutRequest(t, stuck.fixture.db, stuck.prepared.WithdrawalID)
			var failed ops.FailedConsumedPayout
			if err := testutil.DoorBehindALockedPayoutCase(t, stuck.fixture.db, stuck.prepared.WithdrawalID,
				func() (err error) {
					failed, err = failConsumedPayoutAsRuntime(t, stuck.fixture.db, request)
					return err
				}); err != nil {
				t.Fatalf("fail the proven payout: %v", err)
			}
			if failed.Status != "failed" || failed.FailureCode != ops.ConsumedPayoutCode ||
				failed.TxHash != stuck.prepared.TxHash || failed.Nonce != fmt.Sprint(signed.Nonce()) ||
				failed.ProofBlockPosition != 1 || failed.AccountNonce != fmt.Sprint(signed.Nonce()+1) ||
				failed.ReleasedHolds != 2 || failed.FailedBy != "owner@example.test" ||
				failed.ConsoleAuditEventID != request.ConsoleAuditEventID || failed.AuditEventID == uuid.Nil {
				t.Fatalf("the door answered %+v", failed)
			}
			state := loadFailedPayout(t, stuck.fixture.db, stuck.prepared.WithdrawalID)
			if state.Withdrawal != "failed" || state.FailureCode == nil || *state.FailureCode != ops.ConsumedPayoutCode ||
				state.Allocation != "replaced" || state.ActiveHolds != 0 ||
				state.ReleasedHolds != 2 || state.OpenCases != 0 || state.CancelledCases == 0 ||
				state.FailedEvents != 1 || state.AuditActor == nil || *state.AuditActor != "owner@example.test" {
				t.Fatalf("the failed payout is %+v", state)
			}

			// The lane leaves a failed payout alone: no send, no settlement.
			sends := len(node.sent)
			reconcilePayouts(t, stuck.fixture, node, 2)
			if _, err := stuck.fixture.store.ProcessNextCanonicalWithdrawalForNetworks(
				t.Context(), "settlement-worker", []uuid.UUID{stuck.fixture.blockchainID},
			); !errors.Is(err, ErrNoCanonicalWithdrawal) {
				t.Fatalf("settlement after the door = %v, want nothing to settle", err)
			}
			if after := loadFailedPayout(t, stuck.fixture.db, stuck.prepared.WithdrawalID); len(node.sent) != sends ||
				!reflect.DeepEqual(after, state) {
				t.Fatalf("the lane moved a payout the door failed: %+v, sent %d more", after, len(node.sent)-sends)
			}
		})
	}
}

func TestTheDoorRefusesAPayoutWithoutItsProof(t *testing.T) {
	t.Parallel()
	requireRefusal := func(t *testing.T, err error, code string) {
		t.Helper()
		var refusal *ops.ConsumedPayoutRefusal
		if !errors.As(err, &refusal) || refusal.Code != code {
			t.Fatalf("door error = %v, want the %s refusal", err, code)
		}
	}
	t.Run("nothing is proven", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
		before := loadPayoutLane(t, fixture.db, fixture.prepared.WithdrawalID)
		_, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
			fixture.prepared.WithdrawalID))
		requireRefusal(t, err, ops.ConsumedNonceNotProven)
		requirePayoutUntouched(t, fixture.db, stuckPayout{prepared: fixture.prepared}, before)
	})
	t.Run("the proof's block was orphaned", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
		signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
		reconcilePayouts(t, fixture.preparationFixture, consumedNonceNode(signed), 1)
		sinkProofs(t, fixture.db, fixture.blockchainID)
		if proofs := loadPayoutProofs(t, fixture.db, fixture.prepared); len(proofs) != 1 || proofs[0].Position != 1 {
			t.Fatalf("proofs %+v, want one at block 1", proofs)
		}
		testutil.MustExec(t, fixture.db, `
			UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = 1`, fixture.blockchainID)
		_, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
			fixture.prepared.WithdrawalID))
		requireRefusal(t, err, ops.ConsumedNonceNotProven)
	})
	t.Run("its own bytes landed", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, fixture.prepared.TxHash, "detected")
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
		// The proof alone, as a node that raced the scanner would leave it.
		var block struct {
			ID   uuid.UUID `gorm:"column:id"`
			Hash string    `gorm:"column:block_hash"`
		}
		if err := fixture.db.Raw(`SELECT id, block_hash FROM chain_blocks WHERE blockchain_id = ? AND position = 0`,
			fixture.blockchainID).Scan(&block).Error; err != nil {
			t.Fatal(err)
		}
		nonce := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes()).Nonce()
		check := ConsumedNonceCheck{BlockchainID: fixture.blockchainID, Address: fixture.signerAddress,
			Nonce: fmt.Sprint(nonce), BlockID: block.ID, BlockPosition: 0, BlockHash: block.Hash,
			ReorgDepth: testReorgDepth}
		if err := RecordNonceConsumption(fixture.db, check, nonce+1, preparationProviderID, "probe"); err != nil {
			t.Fatal(err)
		}
		_, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
			fixture.prepared.WithdrawalID))
		requireRefusal(t, err, ops.ConsumedNonceNotProven)
	})
	t.Run("the confirmation depth grew past its proof", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
		signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
		reconcilePayouts(t, fixture.preparationFixture, consumedNonceNode(signed), 1)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 3, testReorgDepth)
		_, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
			fixture.prepared.WithdrawalID))
		requireRefusal(t, err, ops.ConsumedNonceNotProven)
	})
	t.Run("its own transaction landed and is being confirmed", func(t *testing.T) {
		fixture, prepared, _ := evictedPayoutFixture(t)
		landWithdrawalTransaction(t, fixture.db, fixture.blockchainID, prepared.TxHash, "detected")
		if _, err := fixture.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement-worker"); err != nil {
			t.Fatalf("link the landing: %v", err)
		}
		if state := loadPayoutLane(t, fixture.db, prepared.WithdrawalID); state.Withdrawal != "confirming" ||
			state.Allocation != "broadcast" {
			t.Fatalf("the landed payout is %+v, want confirming on a broadcast nonce", state)
		}
		_, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
			prepared.WithdrawalID))
		requireRefusal(t, err, ops.ConsumedPayoutNotStuck)
	})
	t.Run("a reconciliation is running", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
		signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
		reconcilePayouts(t, fixture.preparationFixture, consumedNonceNode(signed), 1)
		if _, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "running-worker", time.Minute); err != nil {
			t.Fatalf("claim the case: %v", err)
		}
		_, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
			fixture.prepared.WithdrawalID))
		requireRefusal(t, err, ops.ConsumedPayoutInFlight)
	})
	t.Run("the payout is not waiting on a signed transaction", func(t *testing.T) {
		fixture, prepared := seedPreparedReconciliationBase(t)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
		_, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
			prepared.WithdrawalID))
		requireRefusal(t, err, ops.ConsumedPayoutNotStuck)
	})
	t.Run("no such payout", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		_, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db, uuid.New()))
		if !errors.Is(err, ops.ErrConsumedPayoutNotFound) {
			t.Fatalf("door error = %v, want not found", err)
		}
	})
}

// The person, the decision and the attestation must all be the console's, from the last few minutes.
func TestTheDoorNeedsThePersonsOwnAttestation(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
	signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
	reconcilePayouts(t, fixture.preparationFixture, consumedNonceNode(signed), 1)
	sinkProofs(t, fixture.db, fixture.blockchainID)
	withdrawalID := fixture.prepared.WithdrawalID
	before := loadPayoutLane(t, fixture.db, withdrawalID)
	const (
		unattested = "a person must attest the consumer is not this payout"
		another    = "records another decision"
		stale      = "is not from the last few minutes"
		notOurs    = "is not a console operator's decision on a consumed nonce"
		missing    = "does not exist"
		required   = "withdrawal, console audit event and operator are required"
		printable  = "reason must be 1 to 200 printable characters"
	)
	decision := "admin_console.withdrawals.fail_consumed_nonce"
	for name, tc := range map[string]struct {
		edit    func(*ops.FailConsumedPayoutRequest)
		refusal string
	}{
		"no attestation in the call": {refusal: unattested, edit: func(request *ops.FailConsumedPayoutRequest) {
			request.ConsumerIsNotThisPayout = false
		}},
		"the console recorded no attestation": {refusal: another, edit: func(request *ops.FailConsumedPayoutRequest) {
			request.ConsoleAuditEventID = consumedPayoutConsoleAudit(t, fixture.db, withdrawalID,
				consumedPayoutReason, false)
		}},
		"another reason": {refusal: another, edit: func(request *ops.FailConsumedPayoutRequest) {
			request.Reason = "a different story"
		}},
		"another payout's decision": {refusal: another, edit: func(request *ops.FailConsumedPayoutRequest) {
			request.ConsoleAuditEventID = consumedPayoutConsoleAudit(t, fixture.db, uuid.New(),
				consumedPayoutReason, true)
		}},
		"a stale decision": {refusal: stale, edit: func(request *ops.FailConsumedPayoutRequest) {
			request.ConsoleAuditEventID = consoleAuditRow(t, fixture.db, decision, withdrawalID,
				consumedPayoutReason, true, 10*time.Minute)
		}},
		"a decision stamped ahead of the database clock": {refusal: stale,
			edit: func(request *ops.FailConsumedPayoutRequest) {
				request.ConsoleAuditEventID = consoleAuditRow(t, fixture.db, decision, withdrawalID,
					consumedPayoutReason, true, -10*time.Minute)
			}},
		"another action": {refusal: notOurs, edit: func(request *ops.FailConsumedPayoutRequest) {
			request.ConsoleAuditEventID = consoleAuditRow(t, fixture.db, "admin_console.treasury.count",
				withdrawalID, consumedPayoutReason, true, 0)
		}},
		"no console event": {refusal: missing, edit: func(request *ops.FailConsumedPayoutRequest) {
			request.ConsoleAuditEventID = uuid.New()
		}},
		"no console event named": {refusal: required, edit: func(request *ops.FailConsumedPayoutRequest) {
			request.ConsoleAuditEventID = uuid.Nil
		}},
		"an empty reason": {refusal: printable, edit: func(request *ops.FailConsumedPayoutRequest) {
			request.Reason = "  "
		}},
		"a reason too long": {refusal: printable, edit: func(request *ops.FailConsumedPayoutRequest) {
			request.Reason = strings.Repeat("r", 201)
		}},
		"a reason with a control character": {refusal: printable, edit: func(request *ops.FailConsumedPayoutRequest) {
			request.Reason = "manual\ntransfer"
		}},
	} {
		t.Run(name, func(t *testing.T) {
			request := consumedPayoutRequest(t, fixture.db, withdrawalID)
			tc.edit(&request)
			_, err := failConsumedPayoutAsRuntime(t, fixture.db, request)
			if !errors.Is(err, ops.ErrInvalidConsumedPayout) || !strings.Contains(err.Error(), tc.refusal) {
				t.Fatalf("door error = %v, want an invalid request: %s", err, tc.refusal)
			}
		})
	}
	requirePayoutUntouched(t, fixture.db, stuckPayout{prepared: fixture.prepared}, before)
	// Control: the same payout, with the person's own decision, fails; that decision then backs nothing more.
	request := consumedPayoutRequest(t, fixture.db, withdrawalID)
	if _, err := failConsumedPayoutAsRuntime(t, fixture.db, request); err != nil {
		t.Fatalf("the attested door refused: %v", err)
	}
	if _, err := failConsumedPayoutAsRuntime(t, fixture.db, request); !errors.Is(err, ops.ErrInvalidConsumedPayout) ||
		!strings.Contains(err.Error(), "was already used") {
		t.Fatalf("the door on a spent console row = %v, want it refused as already used", err)
	}
	_, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db, withdrawalID))
	var refusal *ops.ConsumedPayoutRefusal
	if !errors.As(err, &refusal) || refusal.Code != ops.ConsumedPayoutNotStuck {
		t.Fatalf("the door on a failed payout = %v, want the %s refusal", err, ops.ConsumedPayoutNotStuck)
	}
}

// The schema keeps both steps to the proof, whoever writes them.
func TestTheSchemaFailsAPayoutOnlyOnItsProof(t *testing.T) {
	t.Parallel()
	const replace = `
		UPDATE evm_nonce_allocations SET status = 'replaced', updated_at = clock_timestamp()
		 WHERE withdrawal_id = ?`
	const release = `
		WITH db_time AS MATERIALIZED (SELECT clock_timestamp() AS now)
		UPDATE withdrawal_reservations
		   SET status = 'released', release_reason_code = 'nonce_consumed_elsewhere', released_by = 'probe',
		       terminal_at = db_time.now, updated_at = db_time.now
		  FROM db_time
		 WHERE withdrawal_id = ? AND status = 'active'`
	t.Run("replaced without a proof", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		testutil.RequireRefusal(t, fixture.db.Exec(replace, fixture.prepared.WithdrawalID).Error, "55000",
			"an EVM nonce allocation is replaced only on proof that another transaction took its nonce",
			"replace a payout's allocation with no proof")
	})
	t.Run("released before the nonce is replaced", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		testutil.RequireRefusal(t, fixture.db.Exec(release, fixture.prepared.WithdrawalID).Error, "55000",
			"a payout hold is released for a consumed nonce only once its nonce is proven taken",
			"release a payout's holds on a live nonce")
	})
	t.Run("proven, then the confirmation depth grew past the proof", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
		signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
		reconcilePayouts(t, fixture.preparationFixture, consumedNonceNode(signed), 1)
		sinkProofs(t, fixture.db, fixture.blockchainID)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 3, testReorgDepth+1)
		testutil.RequireRefusal(t, fixture.db.Exec(replace, fixture.prepared.WithdrawalID).Error, "55000",
			"an EVM nonce allocation is replaced only on proof that another transaction took its nonce",
			"replace a payout's allocation on a proof no longer confirmed")
	})
	t.Run("proven, and both steps in order", func(t *testing.T) {
		fixture := seedReconciliationFixture(t)
		confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
		signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
		reconcilePayouts(t, fixture.preparationFixture, consumedNonceNode(signed), 1)
		sinkProofs(t, fixture.db, fixture.blockchainID)
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(replace, fixture.prepared.WithdrawalID).Error; err != nil {
				return err
			}
			return tx.Exec(release, fixture.prepared.WithdrawalID).Error
		})
		if err != nil {
			t.Fatalf("the proven steps were refused: %v", err)
		}
	})
}

// The route maps the door's answers and runs it as the role the API server has.
func TestTheConsumedNonceRouteRunsTheDoor(t *testing.T) {
	t.Parallel()
	stuck := stuckPayouts()["in reconciliation"](t)
	confirmPayoutChain(t, stuck.fixture.db, stuck.fixture.blockchainID, 1, testReorgDepth)
	principal := consumedPayoutPrincipal(t)
	send := func(runtime *gorm.DB, withdrawalID uuid.UUID, body map[string]any) (int, map[string]any) {
		router := routes.NewRouter(func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				next.ServeHTTP(w, r.WithContext(apiauth.WithPrincipal(r.Context(), principal)))
			})
		})
		publicapi.NewConsumedPayoutHandler(runtime).Register(router)
		encoded, err := json.Marshal(body)
		if err != nil {
			t.Fatal(err)
		}
		request := httptest.NewRequestWithContext(context.Background(), http.MethodPost,
			"/api/v1/admin/payouts/"+withdrawalID.String()+"/fail-consumed-nonce", strings.NewReader(string(encoded)))
		request.Header.Set("Content-Type", "application/json")
		response := httptest.NewRecorder()
		router.ServeHTTP(response, request)
		var decoded map[string]any
		if err := json.Unmarshal(response.Body.Bytes(), &decoded); err != nil {
			t.Fatalf("decode %d %s: %v", response.Code, response.Body.String(), err)
		}
		return response.Code, decoded
	}
	withdrawalID := stuck.prepared.WithdrawalID
	decision := func() map[string]any {
		return map[string]any{
			"reason": consumedPayoutReason, "consumer_is_not_this_payout": true,
			"console_audit_event_id": consumedPayoutConsoleAudit(t, stuck.fixture.db, withdrawalID,
				consumedPayoutReason, true).String(),
		}
	}
	testutil.WithPostgresRole(t, stuck.fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if status, body := send(runtime, withdrawalID, decision()); status != http.StatusConflict ||
			body["error"].(map[string]any)["code"] != ops.ConsumedNonceNotProven {
			t.Fatalf("before the proof: %d %v, want 409 %s", status, body, ops.ConsumedNonceNotProven)
		}
		unattested := decision()
		unattested["consumer_is_not_this_payout"] = false
		if status, _ := send(runtime, withdrawalID, unattested); status != http.StatusBadRequest {
			t.Fatalf("without the attestation: %d, want 400", status)
		}
		if status, _ := send(runtime, uuid.New(), decision()); status != http.StatusBadRequest {
			t.Fatalf("another payout's decision: %d, want 400", status)
		}
	})
	signed := reconciliationTestTransaction(t, stuck.prepared.SignedTransactionBytes())
	reconcilePayouts(t, stuck.fixture, consumedNonceNode(signed), stuck.ticks)
	sinkProofs(t, stuck.fixture.db, stuck.fixture.blockchainID)
	testutil.WithPostgresRole(t, stuck.fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		status, body := send(runtime, withdrawalID, decision())
		_, constant := body["failure_code"]
		if status != http.StatusOK || body["payout_id"] != withdrawalID.String() || body["released_holds"] != float64(2) ||
			body["by"] == nil || body["at"] == nil || constant {
			t.Fatalf("with the proof: %d %v, want 200 and the failure, without its constants", status, body)
		}
		var failed string
		if err := stuck.fixture.db.Raw(`SELECT status || '/' || failure_code FROM withdrawals WHERE id = ?`,
			withdrawalID).Row().Scan(&failed); err != nil || failed != "failed/"+ops.ConsumedPayoutCode {
			t.Fatalf("the payout is %q (%v), want failed/%s", failed, err, ops.ConsumedPayoutCode)
		}
		if status, body := send(runtime, withdrawalID, decision()); status != http.StatusConflict ||
			body["error"].(map[string]any)["code"] != ops.ConsumedPayoutNotStuck {
			t.Fatalf("a second call: %d %v, want 409 %s", status, body, ops.ConsumedPayoutNotStuck)
		}
		ghost := uuid.New()
		ghostDecision := map[string]any{
			"reason": consumedPayoutReason, "consumer_is_not_this_payout": true,
			"console_audit_event_id": consumedPayoutConsoleAudit(t, stuck.fixture.db, ghost,
				consumedPayoutReason, true).String(),
		}
		if status, _ := send(runtime, ghost, ghostDecision); status != http.StatusNotFound {
			t.Fatalf("no such payout: %d, want 404", status)
		}
	})
}

func consumedPayoutPrincipal(t *testing.T) apiauth.Principal {
	t.Helper()
	digest := sha256.Sum256([]byte("console-service-key"))
	verifier, err := apiauth.NewVerifier(
		`[{"id":"console","sha256":"` + hex.EncodeToString(digest[:]) + `","scopes":["admin:chains"]}]`)
	if err != nil {
		t.Fatal(err)
	}
	principal, ok := verifier.Authenticate("console-service-key")
	if !ok {
		t.Fatal("authenticate the console key")
	}
	return principal
}
