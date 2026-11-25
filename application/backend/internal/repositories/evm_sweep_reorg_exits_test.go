package repositories_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/models"
	"fiatless/internal/ops"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// A settled EVM sweep leg a reorg took off chain: its case is open, its leg reorg_pending, the network frozen.
type reorgedSweep struct {
	prepared preparedFixture
	attempt  evmsweep.PreparedSweepAttempt
	reorg    sweepReorgFixture
}

func settleAndReorgSweep(t *testing.T) reorgedSweep {
	t.Helper()
	return settleAndReorgSweepCharging(t, sweepReorgFeeAtomic)
}

// The same, its first block charging feeAtomic.
func settleAndReorgSweepCharging(t *testing.T, feeAtomic string) reorgedSweep {
	t.Helper()
	fixture, prepared := seedBroadcastSweep(t)
	writeSweepCanonicalTransfer(t, fixture, prepared.TxHash, sweepReorgPrincipalAtomic, feeAtomic)
	if _, err := settleSweepOnce(t, fixture); err != nil {
		t.Fatalf("link canonical sweep transfer: %v", err)
	}
	advanceConfirmationCheckpoint(t, fixture.db, fixture.checkpoint.ID, fixture.block.Position+2, fixture.block.Position+2)
	confirmSweepThroughRuntime(t, fixture.db, fixture.asset.BlockchainID)
	if settled, err := settleSweepOnce(t, fixture); err != nil || !settled.Settled {
		t.Fatalf("settle canonical sweep transfer: %+v %v", settled, err)
	}
	var transaction struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := fixture.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		fixture.asset.BlockchainID, prepared.TxHash).Scan(&transaction).Error; err != nil {
		t.Fatal(err)
	}
	sweep := reorgedSweep{prepared: fixture, attempt: prepared, reorg: sweepReorgFixture{
		db: fixture.db, blockchainID: fixture.asset.BlockchainID, transactionID: transaction.ID,
		executionID: prepared.ExecutionID, blockPosition: fixture.block.Position,
		checkpointID: fixture.checkpoint.ID,
	}}
	reorgSweepTransaction(t, sweep.reorg)
	if state := readSweepReorgState(t, sweep); state != (sweepReorgState{"open", "reorg_pending", 1}) {
		t.Fatalf("after the reorg = %+v, want an open case, a reorg_pending leg and the network frozen", state)
	}
	return sweep
}

// The same bytes re-mined in a later block, where the transfer reverted: fee only, as the EVM decoder writes it.
func writeFailedReinclusion(t *testing.T, fixture preparedFixture, block models.ChainBlock, txHash, feeAtomic string) {
	t.Helper()
	revision := publishSweepNativeAllowlistRevision(t, fixture.db, fixture.asset)
	writer, err := canonical.NewWriter(fixture.db,
		canonical.WithAddressMode(fixture.asset.BlockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	source := strings.ToLower(*fixture.wallet.Address)
	treasury := strings.ToLower(sweepTreasuryAddress)
	fee := exactAtomic(t, feeAtomic)
	failed := false
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	eventKey := "evm:" + txHash + ":fee"
	batch := canonical.Batch{
		BlockchainID: fixture.asset.BlockchainID, AllowlistRevision: revision,
		Source: models.ChainEventSourceNode, Provider: "geth:test",
		Status: models.ChainEventStatusCanonical, Finality: models.ChainFinalityProvisional,
		ObservedAt:      time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"eth_getBlockByNumber","attempt":1}`),
		Transactions: []canonical.Transaction{{
			TxHash:           txHash,
			Block:            canonical.BlockReference{ID: &block.ID, Position: block.Position, Hash: *block.BlockHash},
			TransactionIndex: 0,
			SenderAddress:    &source, RecipientAddress: &treasury,
			Fee: &fee, RawFee: &feeAtomic, Succeeded: &failed,
			Metadata: []byte(`{"type":"legacy","nonce":0}`),
			Events: []canonical.Event{{
				EventKey: eventKey, TxID: txHash, EventKind: "evm_transaction_fee",
				ObservationKey: *block.BlockHash + ":" + eventKey,
				EventTime:      &eventTime, Metadata: []byte(`{}`),
				Effects: []canonical.Effect{{
					EffectKey: "payer:" + source, EffectIndex: 0,
					ChainAssetID: fixture.asset.NativeAssetID, Address: source,
					Amount: fee.Neg(), RawAmount: "-" + feeAtomic,
					Kind: models.ChainEffectKindFee, Metadata: []byte(`{}`),
				}},
			}},
		}},
	}
	if _, err := writer.Write(context.Background(), batch); err != nil {
		t.Fatalf("write the failed re-inclusion: %v", err)
	}
}

// Confirms a re-inclusion written at block through the confirmation lane, as the runtime role.
func confirmReinclusion(t *testing.T, sweep reorgedSweep, block models.ChainBlock) {
	t.Helper()
	advanceConfirmationCheckpoint(t, sweep.reorg.db, sweep.reorg.checkpointID, block.Position+2, block.Position+2)
	testutil.WithPostgresRole(t, sweep.reorg.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		confirmSweepThroughRuntime(t, runtime, sweep.reorg.blockchainID)
	})
}

// The scanner is current and on the newest activated revision, as the payout claim and the resend both require.
func healSweepCheckpoint(t *testing.T, sweep reorgedSweep) {
	t.Helper()
	testutil.MustExec(t, sweep.reorg.db, `
		UPDATE chain_sync_checkpoints
		   SET allowlist_revision = (SELECT max(revision) FROM asset_allowlist_revisions
		                              WHERE blockchain_id = ? AND activated_at <= clock_timestamp()),
		       observed_position = next_position - 1, scanner_lag = 0,
		       version = version + 1, updated_at = clock_timestamp()
		 WHERE id = ?`, sweep.reorg.blockchainID, sweep.reorg.checkpointID)
}

// A fully funded native payout on the sweep's network, through the EVM claim as the runtime role.
func claimPayoutBesideSweep(t *testing.T, sweep reorgedSweep) (bool, error) {
	t.Helper()
	asset := sweep.prepared.asset
	healSweepCheckpoint(t, sweep)
	now := time.Now().UTC()
	amount := testutil.MustParseExactAmount("0.000000001")
	withdrawal := models.Withdrawal{
		ID: uuid.New(), BlockchainID: asset.BlockchainID, ChainAssetID: asset.NativeAssetID,
		AllowlistRevision: 1, Source: "treasury", Amount: amount, RawAmount: amount.String(),
		DestinationType:    models.WithdrawalDestinationAddress,
		DestinationAddress: "0x52908400098527886E0F7030069857D2E4169EE7",
		FeePolicy:          models.WithdrawalFeePolicyNormal, Status: models.WithdrawalStatusQueued,
		MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "reorged-sweep-payout",
	}
	if err := sweep.reorg.db.Omit(clause.Associations).Create(&withdrawal).Error; err != nil {
		t.Fatalf("create the payout: %v", err)
	}
	var (
		claimed *evmoutbound.Execution
		err     error
	)
	testutil.WithPostgresRole(t, sweep.reorg.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		payouts, storeErr := evmoutbound.NewStore(runtime)
		if storeErr != nil {
			t.Fatal(storeErr)
		}
		claimed, err = payouts.ClaimForNetworks(t.Context(), "reorged-sweep-payout-worker", time.Minute,
			[]uuid.UUID{asset.BlockchainID})
	})
	return claimed != nil && claimed.Lease.WithdrawalID == withdrawal.ID, err
}

type sweepReorgState struct {
	Case      string
	Execution string
	Frozen    int64
}

func readSweepReorgState(t *testing.T, sweep reorgedSweep) sweepReorgState {
	t.Helper()
	var state sweepReorgState
	if err := sweep.reorg.db.Raw(`SELECT status FROM evm_sweep_canonical_reorg_cases
		WHERE evm_sweep_leg_execution_id = ? ORDER BY generation DESC LIMIT 1`,
		sweep.reorg.executionID).Scan(&state.Case).Error; err != nil {
		t.Fatal(err)
	}
	if err := sweep.reorg.db.Raw(`SELECT status FROM evm_sweep_leg_executions WHERE id = ?`,
		sweep.reorg.executionID).Scan(&state.Execution).Error; err != nil {
		t.Fatal(err)
	}
	state.Frozen = sweepScalar(t, sweep.reorg.db, `SELECT count(*) FROM project_asset_accounts
		WHERE blockchain_id = ? AND status = 'frozen'`, sweep.reorg.blockchainID)
	return state
}

func sweepReorgCaseID(t *testing.T, sweep reorgedSweep) uuid.UUID {
	t.Helper()
	var row struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := sweep.reorg.db.Raw(`SELECT id FROM evm_sweep_canonical_reorg_cases
		WHERE evm_sweep_leg_execution_id = ? ORDER BY generation DESC LIMIT 1`,
		sweep.reorg.executionID).Scan(&row).Error; err != nil || row.ID == uuid.Nil {
		t.Fatalf("load the sweep's reorg case: %s %v", row.ID, err)
	}
	return row.ID
}

func legAttention(t *testing.T, sweep reorgedSweep) string {
	t.Helper()
	var reason *string
	if err := sweep.reorg.db.Raw(`SELECT attention_reason_code FROM evm_sweep_leg_executions WHERE id = ?`,
		sweep.reorg.executionID).Scan(&reason).Error; err != nil {
		t.Fatal(err)
	}
	if reason == nil {
		return ""
	}
	return *reason
}

func netOf(t *testing.T, feeAtomic string) *big.Rat {
	t.Helper()
	fee, ok := new(big.Rat).SetString(exactAtomic(t, feeAtomic).String())
	if !ok {
		t.Fatal("unparsable fee")
	}
	return fee.Neg(fee)
}

// A leg re-included as failed takes that outcome, as a failed first inclusion does, and the network thaws.
func TestASweepLegReincludedAsFailedTakesThatOutcomeAndThawsTheNetwork(t *testing.T) {
	t.Parallel()
	sweep := settleAndReorgSweep(t)
	const reincludedFee = "25000000000000"
	block := advanceNativeFreshnessReference(t, sweep.prepared.nativeObservationFixture, 3)
	writeFailedReinclusion(t, sweep.prepared, block, sweep.attempt.TxHash, reincludedFee)
	confirmReinclusion(t, sweep, block)

	if state := readSweepReorgState(t, sweep); state != (sweepReorgState{"resolved", "operator_attention", 0}) {
		t.Fatalf("after the failed re-inclusion = %+v, want the case resolved, the leg parked, nothing frozen", state)
	}
	if reason := legAttention(t, sweep); reason != "protocol_execution_failed" {
		t.Fatalf("the leg parked as %q, want protocol_execution_failed as a failed first inclusion parks", reason)
	}
	// The principal never left, and the ledger charges the fee the failed inclusion burned, once.
	if got, want := sweepTransactionNet(t, sweep.reorg.db, sweep.reorg.transactionID), netOf(t, reincludedFee); got.Cmp(want) != 0 {
		t.Fatalf("the sweep's net = %s, want %s", got.RatString(), want.RatString())
	}
	var payload []byte
	if err := sweep.reorg.db.Raw(`SELECT payload FROM outbox_events
		WHERE event_type = 'sweep.reorg_resolved' AND aggregate_id = ?`, sweep.reorg.executionID.String()).
		Row().Scan(&payload); err != nil {
		t.Fatalf("the resolution emitted no event: %v", err)
	}
	var event struct {
		Status string `json:"status"`
	}
	if err := json.Unmarshal(payload, &event); err != nil || event.Status != "operator_attention" {
		t.Fatalf("the resolution event says %s (%v), want the leg's operator_attention", payload, err)
	}
	if claimed, err := claimPayoutBesideSweep(t, sweep); err != nil || !claimed {
		t.Fatalf("a payout on the thawed network = %v, %v; want it claimed", claimed, err)
	}
}

// The exact bytes re-included elsewhere at another fee settle the leg again, and the ledger charges that fee.
func TestASweepLegReincludedElsewhereAtAnotherFeeSettlesWithThatFee(t *testing.T) {
	t.Parallel()
	sweep := settleAndReorgSweep(t)
	const reincludedFee = "30000000000000"
	block := advanceNativeFreshnessReference(t, sweep.prepared.nativeObservationFixture, 3)
	writeSweepCanonicalTransferAtBlock(t, sweep.prepared, block, sweep.attempt.TxHash,
		sweepReorgPrincipalAtomic, reincludedFee)
	confirmReinclusion(t, sweep, block)

	if state := readSweepReorgState(t, sweep); state != (sweepReorgState{"resolved", "settled", 0}) {
		t.Fatalf("after the re-inclusion = %+v, want the case resolved, the leg settled, nothing frozen", state)
	}
	if got, want := sweepTransactionNet(t, sweep.reorg.db, sweep.reorg.transactionID), netOf(t, reincludedFee); got.Cmp(want) != 0 {
		t.Fatalf("the sweep's net = %s, want %s: the principal nets out, the new block's fee is charged once",
			got.RatString(), want.RatString())
	}
}

// Its exact bytes go out again while the nonce is unconsumed, never flagged; their late return ends the case.
func TestAReorgedSweepLegIsSentAgainAndItsLateReturnThawsTheNetwork(t *testing.T) {
	t.Parallel()
	sweep := settleAndReorgSweep(t)
	var signed types.Transaction
	if err := signed.UnmarshalBinary(sweep.attempt.SignedTransactionBytes()); err != nil {
		t.Fatal(err)
	}
	node := &recoveryNode{canonicalNonce: signed.Nonce(), pending: signed.Nonce(), baseFee: signed.GasFeeCap()}
	healSweepCheckpoint(t, sweep)
	time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	testutil.WithPostgresRole(t, sweep.reorg.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runReconciliation(newRecoveryWorker(t, runtime, sweep.prepared, node)); err != nil {
			t.Fatalf("reconcile the reorged leg: %v", err)
		}
	})
	if len(node.sent) != 1 || !bytes.Equal(node.sent[0], sweep.attempt.SignedTransactionBytes()) {
		t.Fatalf("sent %d times, want the exact persisted bytes once", len(node.sent))
	}
	if flags := sweepScalar(t, sweep.reorg.db, `SELECT count(*) FROM evm_sweep_reconciliation_cases
		WHERE evm_sweep_leg_execution_id = ?`, sweep.reorg.executionID); flags != 0 {
		t.Fatalf("%d reconciliation cases beside the reorged leg, want none: its reorg case names it", flags)
	}
	if state := readSweepReorgState(t, sweep); state != (sweepReorgState{"open", "reorg_pending", 1}) {
		t.Fatalf("while the bytes are away = %+v, want the case open and the network frozen", state)
	}

	reappearSweepTransaction(t, sweep.reorg)
	if state := readSweepReorgState(t, sweep); state != (sweepReorgState{"resolved", "settled", 0}) {
		t.Fatalf("after the bytes landed = %+v, want the case resolved, the leg settled, nothing frozen", state)
	}
	if claimed, err := claimPayoutBesideSweep(t, sweep); err != nil || !claimed {
		t.Fatalf("a payout on the thawed network = %v, %v; want it claimed", claimed, err)
	}
}

// The node's refusal is its JSON-RPC answer.
type sendRefusal struct{}

func (sendRefusal) Error() string  { return "insufficient funds for gas * price + value" }
func (sendRefusal) ErrorCode() int { return -32000 }

// A node refusing a reorged leg's bytes leaves the case paging, not the lane failing and the replica unready.
func TestANodeRefusingAReorgedSweepLegDoesNotFailTheLane(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		sendErr error
		fails   bool
	}{
		{"the node refuses the bytes", sendRefusal{}, false},
		{"the node cannot be reached", errors.New("connection refused"), true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sweep := settleAndReorgSweep(t)
			var signed types.Transaction
			if err := signed.UnmarshalBinary(sweep.attempt.SignedTransactionBytes()); err != nil {
				t.Fatal(err)
			}
			node := &recoveryNode{canonicalNonce: signed.Nonce(), pending: signed.Nonce(),
				baseFee: signed.GasFeeCap(), sendErr: tc.sendErr}
			healSweepCheckpoint(t, sweep)
			time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
			var err error
			testutil.WithPostgresRole(t, sweep.reorg.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				err = runReconciliation(newRecoveryWorker(t, runtime, sweep.prepared, node))
			})
			if len(node.sent) != 1 {
				t.Fatalf("sent %d times, want once", len(node.sent))
			}
			if (err != nil) != tc.fails {
				t.Fatalf("the reconciliation cycle = %v, want it failed=%v", err, tc.fails)
			}
			if state := readSweepReorgState(t, sweep); state != (sweepReorgState{"open", "reorg_pending", 1}) {
				t.Fatalf("after the refused send = %+v, want the case open and the network frozen", state)
			}
		})
	}
}

// A nonce another transaction took leaves nothing to send: the audited door ends the case and thaws the network.
func TestTheReorgDoorEndsASweepCaseWhoseBytesCannotLand(t *testing.T) {
	t.Parallel()
	sweep := settleAndReorgSweep(t)
	var signed types.Transaction
	if err := signed.UnmarshalBinary(sweep.attempt.SignedTransactionBytes()); err != nil {
		t.Fatal(err)
	}
	node := &recoveryNode{canonicalNonce: signed.Nonce() + 1, baseFee: signed.GasFeeCap()}
	healSweepCheckpoint(t, sweep)
	time.Sleep(recoveryRetryDelay + 5*time.Millisecond)
	caseID := sweepReorgCaseID(t, sweep)
	request := ops.SupersedeReorgCaseRequest{CaseID: caseID, Operator: "reorg-operator",
		Reason: "nonce taken at the scanner's block; the bytes cannot land"}
	var (
		ended ops.SupersededReorgCase
		err   error
	)
	testutil.WithPostgresRole(t, sweep.reorg.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runReconciliation(newRecoveryWorker(t, runtime, sweep.prepared, node)); err != nil {
			t.Fatalf("reconcile the reorged leg: %v", err)
		}
		if len(node.sent) != 0 {
			t.Fatalf("sent %d times over a taken nonce, want none", len(node.sent))
		}
		if flags := sweepScalar(t, runtime, `SELECT count(*) FROM evm_sweep_reconciliation_cases
			WHERE evm_sweep_leg_execution_id = ?`, sweep.reorg.executionID); flags != 0 {
			t.Fatalf("%d reconciliation cases beside the reorged leg, want none", flags)
		}
		ended, err = ops.SupersedeReorgCase(t.Context(), runtime, request)
	})
	if err != nil {
		t.Fatalf("the door on the sweep's reorg case: %v", err)
	}
	if ended.CaseID != caseID || ended.ExecutionID != sweep.reorg.executionID || ended.WithdrawalID != uuid.Nil {
		t.Fatalf("the door ended %+v, want the sweep leg's case", ended)
	}
	if state := readSweepReorgState(t, sweep); state != (sweepReorgState{"resolved", "operator_attention", 0}) {
		t.Fatalf("after the door = %+v, want the case resolved, the leg parked, nothing frozen", state)
	}
	if reason := legAttention(t, sweep); reason != ops.ReorgCaseClosedCode {
		t.Fatalf("the leg parked as %q, want %s", reason, ops.ReorgCaseClosedCode)
	}
	if got := sweepScalar(t, sweep.reorg.db, `
		SELECT count(*) FROM evm_sweep_canonical_reorg_cases AS reorg_case
		  JOIN audit_events AS audit ON audit.id = reorg_case.superseded_audit_event_id
		 WHERE reorg_case.id = ? AND reorg_case.superseded_reason_code = ?
		   AND audit.action = 'sweep.canonical_reorg_superseded' AND audit.actor_id = ?
		   AND audit.metadata->>'reason' = ?`,
		caseID, ops.ReorgCaseClosedCode, request.Operator, request.Reason); got != 1 {
		t.Fatal("the superseded case names no audit row with the operator and the reason")
	}
	if claimed, err := claimPayoutBesideSweep(t, sweep); err != nil || !claimed {
		t.Fatalf("a payout on the thawed network = %v, %v; want it claimed", claimed, err)
	}
	if _, err := ops.SupersedeReorgCase(t.Context(), sweep.reorg.db, request); !errors.Is(err, ops.ErrReorgCaseResolved) {
		t.Fatalf("a second door on the case = %v, want ErrReorgCaseResolved", err)
	}
}

// A case parked on diverging evidence is no longer absorbing: the door ends it.
func TestTheReorgDoorEndsAParkedSweepCase(t *testing.T) {
	t.Parallel()
	sweep := settleAndReorgSweep(t)
	caseID := sweepReorgCaseID(t, sweep)
	testutil.MustExec(t, sweep.reorg.db, `
		UPDATE evm_sweep_canonical_reorg_cases
		   SET status = 'operator_attention', operator_attention_at = clock_timestamp(),
		       attention_reason_code = 'reappeared_sender_mismatch', updated_at = clock_timestamp()
		 WHERE id = ?`, caseID)
	testutil.MustExec(t, sweep.reorg.db, `
		UPDATE evm_sweep_leg_executions
		   SET status = 'operator_attention', attention_reason_code = 'reappeared_sender_mismatch',
		       attention_requested_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, sweep.reorg.executionID)

	testutil.WithPostgresRole(t, sweep.reorg.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := ops.SupersedeReorgCase(t.Context(), runtime, ops.SupersedeReorgCaseRequest{
			CaseID: caseID, Operator: "reorg-operator", Reason: "the leg was checked by hand",
		}); err != nil {
			t.Fatalf("the door on a parked sweep case: %v", err)
		}
	})
	if state := readSweepReorgState(t, sweep); state != (sweepReorgState{"resolved", "operator_attention", 0}) {
		t.Fatalf("after the door = %+v, want the case resolved and nothing frozen", state)
	}
	if reason := legAttention(t, sweep); reason != "reappeared_sender_mismatch" {
		t.Fatalf("the parked leg now says %q, want its own reason kept", reason)
	}
}

// The schema's side of the door: a superseded case names its audit row, and ends only once its leg has moved.
func TestASupersededSweepReorgCaseNamesItsAuditAndMovesItsLegFirst(t *testing.T) {
	t.Parallel()
	sweep := settleAndReorgSweep(t)
	caseID := sweepReorgCaseID(t, sweep)
	db := sweep.reorg.db
	auditID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata,
			occurred_at, created_at)
		VALUES (?, 'admin_user', 'reorg-operator', 'sweep.canonical_reorg_superseded', 'evm_sweep_leg_execution',
			?, '{}'::jsonb, clock_timestamp(), clock_timestamp())`, auditID, sweep.reorg.executionID.String())
	supersede := func(tx *gorm.DB, code, audit any) error {
		return tx.Exec(`
			UPDATE evm_sweep_canonical_reorg_cases
			   SET status = 'resolved', resolved_at = clock_timestamp(), updated_at = clock_timestamp(),
			       superseded_reason_code = ?, superseded_audit_event_id = ?
			 WHERE id = ?`, code, audit, caseID).Error
	}
	parkLeg := func(tx *gorm.DB) error {
		return tx.Exec(`
			UPDATE evm_sweep_leg_executions
			   SET status = 'operator_attention', attention_reason_code = 'closed_by_operator',
			       attention_requested_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ?`, sweep.reorg.executionID).Error
	}

	err := db.Transaction(func(tx *gorm.DB) error { return supersede(tx, nil, nil) })
	testutil.RequireRefusal(t, err, "23514", "invalid EVM sweep canonical reorg case transition open -> resolved",
		"a case ended with no supersession")
	err = db.Transaction(func(tx *gorm.DB) error { return supersede(tx, "closed_by_operator", auditID) })
	testutil.RequireRefusal(t, err, "23514", "ends only after its leg leaves reorg_pending",
		"a superseded case whose leg still waits on it")
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := parkLeg(tx); err != nil {
			return err
		}
		return supersede(tx, "closed_by_operator", nil)
	})
	testutil.RequireRefusal(t, err, "23514", "ck_evm_sweep_canonical_reorg_case_lifecycle",
		"a superseded case with no audit row")
	// And nothing else: without the thaw the case would leave a freeze no case owns.
	err = db.Transaction(func(tx *gorm.DB) error {
		if err := parkLeg(tx); err != nil {
			return err
		}
		if err := supersede(tx, "closed_by_operator", auditID); err != nil {
			return err
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	})
	testutil.RequireRefusal(t, err, "55000", "a resolved EVM sweep canonical reorg case must thaw the accounts only it froze",
		"a superseded case that thawed nothing")
}
