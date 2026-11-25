package evmoutbound

import (
	"bytes"
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/outbound"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// The confirmation lane's answer to a credit a reorg took back: an exact reversal of the asset's funding.
func reverseFunding(t *testing.T, db *gorm.DB, assetID uuid.UUID) {
	t.Helper()
	auditID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at)
		SELECT ?, 'system', 'confirmation-worker', 'ledger.chain_effects.reversed', 'project_asset_account',
		       funding.project_asset_account_id::text, '{}'::jsonb, clock_timestamp()
		  FROM project_asset_postings AS funding
		 WHERE funding.chain_asset_id = ? AND funding.source_type = 'operator_adjustment'`, auditID, assetID)
	testutil.MustExec(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount,
			role, source_type, reverses_posting_id, audit_event_id, created_by, effective_at, created_at)
		SELECT ?, funding.project_asset_account_id, funding.blockchain_id, funding.chain_asset_id, 'debit',
		       funding.amount, funding.raw_amount, 'reversal', 'reversal', funding.id, ?, 'confirmation-worker',
		       clock_timestamp(), clock_timestamp()
		  FROM project_asset_postings AS funding
		 WHERE funding.chain_asset_id = ? AND funding.source_type = 'operator_adjustment'`,
		uuid.New(), auditID, assetID)
}

// CR-4b: a sweep leg's fee as the confirmation lane posts it, from a deposit wallet's confirmed transaction. On an
// OP-stack network its L1 part follows L1 after signing, so no hold bounds it.
func chargeSweepFee(t *testing.T, fixture preparationFixture, fee string) {
	t.Helper()
	now := databaseTime(t, fixture.db)
	required := int64(1)
	policy := models.ConfirmationPolicy{
		ID: uuid.New(), BlockchainID: fixture.blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "refused-send-test", ChangeReason: "sweep fee fixture", ActivatedAt: now.Add(-time.Minute),
		CreatedAt: now.Add(-2 * time.Minute),
	}
	createModel(t, fixture.db, &policy)
	position, blockHash := int64(90), "0x"+strings.Repeat("9", 64)
	block := models.ChainBlock{
		ID: uuid.New(), BlockchainID: fixture.blockchainID, Position: position, BlockHash: &blockHash,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityConfirmed,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, fixture.db, &block)
	amount := testutil.MustParseExactAmount(fee)
	succeeded, current, remaining, progress := true, int64(1), int64(0), int16(100)
	depositWallet := "0x" + strings.Repeat("d", 40)
	transaction := models.ChainTransaction{
		ID: uuid.New(), BlockchainID: fixture.blockchainID, TxHash: "0x" + strings.Repeat("e", 64),
		InclusionBlockID: &block.ID, InclusionPosition: &position, InclusionBlockHash: &blockHash,
		State: models.ChainTransactionStateConfirmed, Succeeded: &succeeded,
		EffectivePolicyID: policy.ID, EffectivePolicyVersion: 1,
		ConfirmationMode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CurrentConfirmationCount: &current, RemainingConfirmationCount: &remaining,
		ProgressPercent: &progress, RequiredPosition: &position, ProcessedPosition: &position,
		ConfirmationCalculatedAt: now, Fee: &amount, RawFee: stringPointer(amount.String()),
		SenderAddress: &depositWallet, ConfirmedAt: &now,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, fixture.db, &transaction)
	event := models.ChainEvent{
		ID: uuid.New(), BlockchainID: fixture.blockchainID, ChainTransactionID: &transaction.ID,
		BlockID: &block.ID, BlockPosition: &position, BlockHash: &blockHash,
		EventKey: "evm:" + transaction.TxHash + ":fee", TxID: transaction.TxHash, EventKind: "evm_fee",
		Source: models.ChainEventSourceNode, Status: models.ChainEventStatusCanonical,
		Finality: models.ChainFinalityConfirmed, AllowlistRevision: 1, EventTime: &now,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now, UpdatedAt: now,
	}
	createModel(t, fixture.db, &event)
	effect := models.ChainEffect{
		ID: uuid.New(), BlockchainID: fixture.blockchainID, EventID: event.ID, EffectKey: "payer:" + depositWallet,
		ChainAssetID: fixture.nativeAssetID, Address: depositWallet, Amount: amount.Neg(),
		RawAmount: "-" + amount.String(), Kind: models.ChainEffectKindFee,
		Metadata: datatypes.JSON([]byte(`{}`)), CreatedAt: now,
	}
	createModel(t, fixture.db, &effect)
	testutil.MustExec(t, fixture.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount,
			role, source_type, chain_effect_id, created_by, effective_at, created_at)
		SELECT ?, account.id, account.blockchain_id, account.chain_asset_id, 'debit', ?::numeric, ?,
		       'network_fee', 'chain_effect', ?, 'confirmation-worker', clock_timestamp(), clock_timestamp()
		  FROM project_asset_accounts AS account
		 WHERE account.blockchain_id = ? AND account.chain_asset_id = ?`,
		uuid.New(), amount.String(), amount.String(), effect.ID, fixture.blockchainID, fixture.nativeAssetID)
}

// A payout whose first send the authorization refused unsent, with the refusal the worker records.
func seedNeverSentReconciliation(t *testing.T, short func(preparationFixture)) reconciliationFixture {
	t.Helper()
	fixture, prepared := seedPreparedReconciliationBase(t)
	short(fixture)
	refusal := fixture.store.WithCanonicalSendAuthorization(t.Context(),
		prepared.canonicalSendRequest(fixture.blockchainID), func(context.Context) error {
			t.Fatal("the authorization let a short project's first send out")
			return nil
		})
	if refusal == nil {
		t.Fatal("the authorization refused nothing")
	}
	if err := fixture.store.DeferInitialBroadcast(t.Context(), prepared, 0, sendRefusalCode(refusal)); err != nil {
		t.Fatalf("defer the refused first send: %v", err)
	}
	var deferred struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := fixture.db.Raw(`SELECT id FROM outbound_reconciliation_cases WHERE signed_transaction_intent_id = ?`,
		prepared.SignedTransactionIntentID).Scan(&deferred).Error; err != nil || deferred.ID == uuid.Nil {
		t.Fatalf("load the deferred case: %v", err)
	}
	return reconciliationFixture{preparationFixture: fixture, prepared: prepared, caseID: deferred.ID}
}

func resolveRefusedCase(t *testing.T, fixture reconciliationFixture) error {
	t.Helper()
	_, err := ops.ResolveCase(t.Context(), fixture.db, ops.ResolveCaseRequest{
		CaseID: fixture.caseID, Outcome: ops.CaseResolved, Code: "project_funded",
		Operator: "owner@example.test", Reason: "the project's shortfall is covered",
	})
	return err
}

func requireOnlyPayoutBytes(t *testing.T, node *fakeOutboundNode, prepared PreparedSignedAttempt, minimum int) {
	t.Helper()
	if len(node.sent) < minimum {
		t.Fatalf("sent %d times, want at least %d", len(node.sent), minimum)
	}
	for _, wire := range node.sent {
		if !bytes.Equal(wire, prepared.SignedTransactionBytes()) {
			t.Fatal("the lane sent other bytes than the payout's own")
		}
	}
}

// CR-4: bytes a node was once given are public, so a short project ledger no longer holds back their re-send.
func TestBytesANodeWasGivenGoOutAgainWhateverTheProjectsLedger(t *testing.T) {
	t.Parallel()
	fixture := seedReconciliationFixture(t)
	node := evictionNode(reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes()))
	// 0 posted against the payout's 1.25 held.
	reverseFunding(t, fixture.db, fixture.tokenAssetID)
	asRuntime(t, fixture.preparationFixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node}, func(worker *Worker) {
		worker.retryDelay = time.Microsecond
		if err := worker.ReconcileNext(t.Context()); err != nil {
			t.Fatalf("reconcile: %v", err)
		}
	})
	state := loadSpikeCase(t, fixture)
	if state.Status != "resolved" || state.Resolution == nil ||
		*state.Resolution != reconciliationRebroadcastResolutionCode {
		t.Fatalf("the case is %+v, want it resolved by the exact re-send", state)
	}
	if lane := loadPayoutLane(t, fixture.db, fixture.prepared.WithdrawalID); lane.Withdrawal != "broadcast" ||
		lane.Allocation != "broadcast" || lane.ActiveHolds != 2 {
		t.Fatalf("the payout is %+v, want broadcast with both holds", lane)
	}
	requireOnlyPayoutBytes(t, node, fixture.prepared, 1)
	if deferred := count(t, fixture.preparationFixture, &OutboundBroadcastAttempt{},
		"withdrawal_id = ? AND status = 'rejected'", fixture.prepared.WithdrawalID); deferred != 0 {
		t.Fatalf("%d refused sends, want none", deferred)
	}
}

// CR-4 and CR-2: bytes no node was given wait while the project is short or frozen, named for why and refunded;
// past the bound the case parks under that name and the lane sends them, so the network is held only that long.
func TestAProjectRefusalOfBytesNeverSentIsNamedThenParksAndTheyGoOut(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		short func(preparationFixture)
		code  string
	}{
		{"a credit a reorg took back", func(fixture preparationFixture) {
			reverseFunding(t, fixture.db, fixture.tokenAssetID)
		}, projectInsolventCode},
		{"a sweep's fee charged past its hold", func(fixture preparationFixture) {
			chargeSweepFee(t, fixture, "1")
		}, projectInsolventCode},
		{"a reorg case froze the network's account", func(fixture preparationFixture) {
			setFrozen(t, fixture, fixture.nativeAssetID, true)
		}, outbound.AccountFrozenCode},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedNeverSentReconciliation(t, test.short)
			node := evictionNode(reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes()))
			nodes := map[uuid.UUID]NodeRPC{fixture.blockchainID: node}
			asRuntime(t, fixture.preparationFixture, nodes, func(worker *Worker) {
				worker.retryDelay = time.Microsecond
				for tick := 0; tick < 5; tick++ {
					if err := worker.ReconcileNext(t.Context()); err != nil {
						t.Fatalf("tick %d: %v", tick, err)
					}
				}
				waiting := loadSpikeCase(t, fixture)
				if waiting.Status != "retry" || waiting.Attention != nil || waiting.LastSafeCode == nil ||
					*waiting.LastSafeCode != test.code || waiting.AttemptCount != 0 || len(node.sent) != 0 {
					t.Fatalf("within the bound the case is %+v after %d sends, want it waiting on %s, refunded",
						waiting, len(node.sent), test.code)
				}
				if refused := count(t, fixture.preparationFixture, &OutboundBroadcastAttempt{},
					"withdrawal_id = ? AND status = 'rejected' AND safe_error_code = ?",
					fixture.prepared.WithdrawalID, test.code); refused != 6 {
					t.Fatalf("%d refusals named %s, want the first send's and five re-sends'", refused, test.code)
				}
				if err := resolveRefusedCase(t, fixture); !errors.Is(err, ops.ErrCaseNotAwaitingOperator) {
					t.Fatalf("resolve-case within the bound = %v, want it refused", err)
				}
				worker.parkRefusedSendAfter = 0
				if err := worker.ReconcileNext(t.Context()); err != nil {
					t.Fatalf("tick past the bound: %v", err)
				}
			})
			parked := loadSpikeCase(t, fixture)
			if parked.Status != "operator_attention" || parked.Attention == nil || *parked.Attention != test.code ||
				parked.LastSafeCode == nil || *parked.LastSafeCode != test.code {
				t.Fatalf("past the bound the case is %+v, want it parked on %s", parked, test.code)
			}
			// The same tick's unowned re-send let the exact bytes out.
			requireOnlyPayoutBytes(t, node, fixture.prepared, 1)
			if lane := loadPayoutLane(t, fixture.db, fixture.prepared.WithdrawalID); lane.Withdrawal != "signing" ||
				lane.Allocation != "reconciliation_required" || lane.ActiveHolds != 2 {
				t.Fatalf("the payout is %+v, want it signing with both holds until its bytes land", lane)
			}
			if err := resolveRefusedCase(t, fixture); err != nil {
				t.Fatalf("resolve-case on the parked case: %v", err)
			}
		})
	}
}

// Neither the scanner's back-pressure nor an admission the payout's own rows refuse ever parks a case.
func TestOnlyTheProjectsRefusalsParkACase(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name  string
		block func(reconciliationFixture)
		code  string
	}{
		{"the scanner falls a block behind", func(fixture reconciliationFixture) {
			testutil.MustExec(t, fixture.db, `UPDATE chain_sync_checkpoints SET scanner_lag = 1,
				updated_at = clock_timestamp() WHERE blockchain_id = ?`, fixture.blockchainID)
		}, canonicalSendDeferredCode},
		{"a new revision disables the asset", func(fixture reconciliationFixture) {
			promoteCanonicalSendDisabledRevision(t, fixture.preparationFixture)
		}, canonicalSendNotAdmittedCode},
	} {
		t.Run(test.name, func(t *testing.T) {
			fixture := seedNeverSentReconciliation(t, func(fixture preparationFixture) {
				reverseFunding(t, fixture.db, fixture.tokenAssetID)
			})
			signed := reconciliationTestTransaction(t, fixture.prepared.SignedTransactionBytes())
			node := &actingNode{fakeOutboundNode: evictionNode(signed), onHead: func() { test.block(fixture) }}
			asRuntime(t, fixture.preparationFixture, map[uuid.UUID]NodeRPC{fixture.blockchainID: node},
				func(worker *Worker) {
					worker.retryDelay = time.Microsecond
					worker.parkRefusedSendAfter = 0
					if err := worker.ReconcileNext(t.Context()); err != nil {
						t.Fatal(err)
					}
				})
			state := loadSpikeCase(t, fixture)
			if state.Status != "retry" || state.Attention != nil || state.LastSafeCode == nil ||
				*state.LastSafeCode != test.code || state.AttemptCount != 0 || len(node.sent) != 0 {
				t.Fatalf("the case is %+v after %d sends, want it waiting on %s, refunded and unparked",
					state, len(node.sent), test.code)
			}
		})
	}
}

// The scanner or an operator acts while the lane reads the node, between a claim and its send: onHead once, at the
// first head read.
type actingNode struct {
	*fakeOutboundNode
	onHead func()
}

func (n *actingNode) HeaderByNumber(ctx context.Context, number *big.Int) (*types.Header, error) {
	if n.onHead != nil {
		n.onHead()
		n.onHead = nil
	}
	return n.fakeOutboundNode.HeaderByNumber(ctx, number)
}

// The first send's refusal names why too: a freeze that lands while the payout is signed.
func TestAFirstSendRefusedForAFreezeNamesIt(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	freezer := &queuedCheckpointFencerSigner{
		TransactionSigner: testWallet(t, strings.Repeat("1", 64)),
		db:                fixture.db, blockchainID: fixture.blockchainID, done: make(chan error, 1),
		write: func(tx *gorm.DB) error {
			return tx.Exec(`UPDATE project_asset_accounts SET status = 'frozen', status_reason_code = 'operator_frozen',
				lock_version = lock_version + 1, updated_at = clock_timestamp()
				WHERE blockchain_id = ? AND chain_asset_id = ?`, fixture.blockchainID, fixture.nativeAssetID).Error
		},
	}
	renewAfterTheQueuedLock(t, fixture.db, func() chan struct{} { return freezer.locked })
	worker := nativeWorker(t, fixture, node)
	network := worker.networks[fixture.blockchainID]
	network.Signer = freezer
	worker.networks[fixture.blockchainID] = network
	if err := worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("process: %v", err)
	}
	if err := <-freezer.done; err != nil {
		t.Fatalf("freeze: %v", err)
	}
	if len(node.sent) != 0 {
		t.Fatalf("sent %d times over a frozen account", len(node.sent))
	}
	if got := count(t, fixture, &OutboundBroadcastAttempt{},
		"withdrawal_id = ? AND status = 'rejected' AND safe_error_code = ?",
		withdrawalID, outbound.AccountFrozenCode); got != 1 {
		t.Fatalf("first sends refused as %s = %d, want 1", outbound.AccountFrozenCode, got)
	}
	if got := count(t, fixture, &OutboundReconciliationCase{},
		"withdrawal_id = ? AND status = 'pending' AND last_safe_error_code = ?",
		withdrawalID, outbound.AccountFrozenCode); got != 1 {
		t.Fatalf("cases waiting on %s = %d, want 1", outbound.AccountFrozenCode, got)
	}
}

// A deferral that parked its case replays as itself, and under no other refusal.
func TestAParkedRefusalReplaysExactly(t *testing.T) {
	t.Parallel()
	fixture := seedNeverSentReconciliation(t, func(fixture preparationFixture) {
		reverseFunding(t, fixture.db, fixture.tokenAssetID)
	})
	lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "park-replay", time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	prepared, err := fixture.store.PrepareReconciliationRebroadcast(t.Context(), lease)
	if err != nil {
		t.Fatal(err)
	}
	for replay := 1; replay <= 2; replay++ {
		if err := fixture.store.DeferReconciliationRebroadcast(
			t.Context(), prepared, time.Second, projectInsolventCode, 0,
		); err != nil {
			t.Fatalf("park, call %d: %v", replay, err)
		}
	}
	if state := loadSpikeCase(t, fixture); state.Status != "operator_attention" || state.Attention == nil ||
		*state.Attention != projectInsolventCode || state.AttemptCount != 1 {
		t.Fatalf("the case is %v, want it parked on %s with the claim's attempt", state, projectInsolventCode)
	}
	if err := fixture.store.DeferReconciliationRebroadcast(
		t.Context(), prepared, time.Second, outbound.AccountFrozenCode, 0,
	); !errors.Is(err, ErrReconciliationRebroadcastConflict) {
		t.Fatalf("a replay under another refusal = %v, want the conflict", err)
	}
}

// The schema refunds a refused send only beside the attempt that recorded the same refusal under this claim.
func TestTheSchemaRefundsARefusedSendOnlyUnderItsOwnRecordedRefusal(t *testing.T) {
	t.Parallel()
	const refund = `
		UPDATE outbound_reconciliation_cases
		   SET status = 'retry', attempt_count = attempt_count - 1,
		       next_attempt_at = clock_timestamp() + interval '1 hour',
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       last_safe_error_code = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'running'`
	const refusal = "reconciliation attempt count may change only on a fenced claim or exact no-send deferral"
	for name, tc := range map[string]struct {
		attempt, refunded string
		refused           bool
	}{
		"the scanner":                  {attempt: canonicalSendDeferredCode, refunded: canonicalSendDeferredCode},
		"an admission":                 {attempt: canonicalSendNotAdmittedCode, refunded: canonicalSendNotAdmittedCode},
		"a shortfall":                  {attempt: projectInsolventCode, refunded: projectInsolventCode},
		"a freeze":                     {attempt: outbound.AccountFrozenCode, refunded: outbound.AccountFrozenCode},
		"another refusal than its own": {attempt: canonicalSendDeferredCode, refunded: projectInsolventCode, refused: true},
		"a code that is no refusal": {attempt: reconciliationObservedMismatchCode,
			refunded: reconciliationObservedMismatchCode, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			fixture := seedReconciliationFixture(t)
			lease, err := fixture.store.claimReconciliationAllNetworks(t.Context(), "refund-probe", time.Minute)
			if err != nil {
				t.Fatal(err)
			}
			prepared, err := fixture.store.PrepareReconciliationRebroadcast(t.Context(), lease)
			if err != nil {
				t.Fatal(err)
			}
			testutil.MustExec(t, fixture.db, `
				UPDATE outbound_broadcast_attempts
				   SET status = 'rejected', safe_error_code = ?, safe_context = ?::jsonb,
				       completed_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE id = ?`, tc.attempt, broadcastAttemptDeferredSafeContext, prepared.BroadcastAttemptID)
			err = fixture.db.Exec(refund, tc.refunded, fixture.caseID).Error
			if tc.refused {
				testutil.RequireRefusal(t, err, "23514", refusal, "refund as "+name)
				return
			}
			if err != nil {
				t.Fatalf("the refund of a send refused by %s was refused: %v", name, err)
			}
			if state := loadSpikeCase(t, fixture); state.AttemptCount != 0 {
				t.Fatalf("the refunded case is %v, want no attempt spent", state)
			}
		})
	}
}
