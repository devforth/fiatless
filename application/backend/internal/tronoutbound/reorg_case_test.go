package tronoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/reqctx"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The scanner's rollback of the payout's detected transaction: the reorg case opens and freezes the accounts.
func (f adoptionFixture) reorgOut(t *testing.T, txHash string) {
	t.Helper()
	f.includeDetected(t, txHash)
	f.reverse(t, txHash)
}

// A block holds the payout's transaction, not yet confirmed, as the live scanner writes it.
func (f adoptionFixture) includeDetected(t *testing.T, txHash string) {
	t.Helper()
	f.seedDetectedTransaction(t, txHash)
	var landed struct {
		ID       uuid.UUID `gorm:"column:id"`
		BlockID  uuid.UUID `gorm:"column:inclusion_block_id"`
		Position int64     `gorm:"column:inclusion_position"`
		Hash     string    `gorm:"column:inclusion_block_hash"`
	}
	if err := f.db.Raw(`SELECT id, inclusion_block_id, inclusion_position, inclusion_block_hash
		FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`, f.blockchainID, txHash).
		Scan(&landed).Error; err != nil || landed.ID == uuid.Nil {
		t.Fatalf("load the detected payout transaction: %v", err)
	}
	// The live scanner writes a detected transaction's events canonical, finality provisional.
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'tron_transaction_fee', 'node', 'canonical', 'provisional', 1,
			now(), now(), now())`,
		uuid.New(), f.blockchainID, landed.BlockID, landed.Position, landed.Hash, landed.ID,
		"tron:"+txHash+":fee", txHash)
}

// Reverts the landed transaction and projects the reorg in one transaction, as the scanner's rewind does.
func (f adoptionFixture) reverse(t *testing.T, txHash string) {
	t.Helper()
	var landedID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, txHash).Row().Scan(&landedID); err != nil {
		t.Fatalf("load the landed payout transaction: %v", err)
	}
	processor, err := confirmationworker.NewProcessor(f.db, "tron-reorg")
	if err != nil {
		t.Fatal(err)
	}
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		var now time.Time
		if err := tx.Raw(`SELECT CURRENT_TIMESTAMP`).Scan(&now).Error; err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE chain_transactions
			   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
			       inclusion_block_hash = NULL, current_confirmation_count = 0,
			       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
			       required_position = NULL, processed_position = NULL, scanner_stale = true, scanner_lag = NULL,
			       confirmation_calculated_at = ?, reverted_at = ?, updated_at = ?
			 WHERE id = ?`, now, now, now, landedID).Error; err != nil {
			return err
		}
		if err := processor.ReverseReorgTx(context.Background(), tx, landedID, now); err != nil {
			return err
		}
		return tx.Exec(`UPDATE chain_events SET status = 'orphaned', updated_at = ?
			WHERE chain_transaction_id = ?`, now, landedID).Error
	}); err != nil {
		t.Fatalf("project the reorg: %v", err)
	}
	if got := f.reorgCase(t); got != "open frozen=1" {
		t.Fatalf("after the reorg the case is %q, want open with the TRX account frozen", got)
	}
}

// The case's status, why it ended and who ended it, and the network's frozen accounts.
func (f adoptionFixture) reorgCase(t *testing.T) string {
	t.Helper()
	return f.text(t, `
		SELECT c.status
		    || COALESCE(' ' || c.superseded_reason_code || ' by ' || audit.actor_type || ':' || audit.actor_id, '')
		    || ' frozen=' || (SELECT count(*) FROM ledger_accounts AS account
		                       WHERE account.blockchain_id = c.blockchain_id AND account.status = 'frozen')
		  FROM outbound_canonical_reorg_cases AS c
		  LEFT JOIN audit_events AS audit ON audit.action = 'withdrawal.canonical_reorg_superseded'
		       AND audit.target_id = c.withdrawal_id::text AND audit.metadata ->> 'case_id' = c.id::text
		 WHERE c.withdrawal_id = ?
		 ORDER BY c.generation DESC LIMIT 1`, f.withdrawalID)
}

func (f adoptionFixture) makeReady(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp()
		WHERE status = 'queued' AND blockchain_id = ?`, f.blockchainID)
}

// The operator's door, as the runtime role the CLI connects as.
func (f adoptionFixture) supersede(t *testing.T, request ops.SupersedeReorgCaseRequest) (ops.SupersededReorgCase, error) {
	t.Helper()
	var (
		ended ops.SupersededReorgCase
		err   error
	)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		ended, err = ops.SupersedeReorgCase(reqctx.WithClient(reqctx.WithRequestID(t.Context(), "door-request-1"),
			"203.0.113.5:41234", "fiatless-cli/1.0"), runtime, request)
	})
	return ended, err
}

func (f adoptionFixture) reorgCaseRequest(t *testing.T, withdrawalID uuid.UUID) ops.SupersedeReorgCaseRequest {
	t.Helper()
	var caseID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM outbound_canonical_reorg_cases WHERE withdrawal_id = ?`,
		withdrawalID).Row().Scan(&caseID); err != nil {
		t.Fatalf("load the reorg case: %v", err)
	}
	return ops.SupersedeReorgCaseRequest{
		CaseID: caseID, Operator: "owner@example.test", Reason: "no node holds the transaction",
	}
}

// The reorg took the payout's block and its window closed: the proof that requeues it ends the case in the
// same transaction, so the freeze no longer stops the payout or the one queued behind it.
func TestAPayoutReorgedOutAndExpiredEndsItsReorgCaseAndThawsTheNetwork(t *testing.T) {
	f := newAdoptionFixture(t)
	other := f.seedPayout(t, f.assetID, "1.5")
	f.park(t, other)
	prepared := f.signAccepted(t, 2*time.Second)
	f.reorgOut(t, prepared.TxHash)

	f.waitForExpiry(t, prepared.Expiration)
	f.makeReady(t)
	node := &treasuryNode{trx: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		if err := worker.RecoverExpired(context.Background()); err != nil {
			t.Fatalf("recover the reorged-out payout: %v", err)
		}
		f.makeReady(t)
		f.cycle(t, worker, 2)
	})

	if got, want := f.reorgCase(t), "resolved expired_without_inclusion by worker:tron-treasury frozen=0"; got != want {
		t.Fatalf("the reorg case is %q, want %q", got, want)
	}
	if got := f.text(t, `SELECT string_agg(status, ',' ORDER BY created_at) FROM withdrawals
		WHERE blockchain_id = ?`, f.blockchainID); got != "broadcast,broadcast" || node.sent != 2 {
		t.Fatalf("payouts are %s after %d sends, want both sent again", got, node.sent)
	}
	// The merchant is shown the bytes now out, not the dead ones the case names.
	resent := f.text(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`, f.withdrawalID)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := repositories.NewSQLExternalAPIStore(runtime, f.networks(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		shown, err := store.GetWithdrawal(t.Context(), f.withdrawalID)
		if err != nil || shown.EffectiveStatus != "broadcast" || shown.TxHash == nil || *shown.TxHash != resent ||
			resent == prepared.TxHash || shown.ChainTransactionID != nil {
			t.Fatalf("the API shows %+v (%v), want broadcast with the resent hash %s and no transaction yet",
				shown, err, resent)
		}
	})
}

// With no attempts left the same proof fails the payout, and the case ends with it.
func TestAReorgedOutPayoutWithNoAttemptsLeftFailsAndEndsItsReorgCase(t *testing.T) {
	f := newAdoptionFixture(t)
	prepared := f.signAccepted(t, 2*time.Second)
	f.spendAttempts(t)
	f.reorgOut(t, prepared.TxHash)
	f.waitForExpiry(t, prepared.Expiration)
	f.recoverAsRuntime(t)

	if got, want := f.reorgCase(t), "resolved attempts_exhausted by worker:tron-treasury frozen=0"; got != want {
		t.Fatalf("the reorg case is %q, want %q", got, want)
	}
	if got := f.text(t, `SELECT status || ' ' || failure_code FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "failed attempts_exhausted" {
		t.Fatalf("withdrawal = %q, want failed attempts_exhausted", got)
	}
}

// No lane can prove the send absent yet, so a person ends the case: the network thaws, and the payout keeps its
// holds until its bytes land or its lane proves them gone.
func TestTheReorgCaseDoorThawsTheNetworkAndLeavesThePayoutItsHolds(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	other := f.seedPayout(t, f.assetID, "1.5")
	f.park(t, other)
	prepared := f.signAccepted(t, time.Hour)
	f.reorgOut(t, prepared.TxHash)
	node := &treasuryNode{trx: plentySun}
	f.makeReady(t)
	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
	if node.sent != 0 {
		t.Fatalf("sent %d payouts while the network was frozen", node.sent)
	}

	request := f.reorgCaseRequest(t, f.withdrawalID)
	for _, refused := range []struct {
		request ops.SupersedeReorgCaseRequest
		want    error
	}{
		{ops.SupersedeReorgCaseRequest{CaseID: request.CaseID, Operator: request.Operator}, ops.ErrInvalidReorgCaseRequest},
		{ops.SupersedeReorgCaseRequest{CaseID: uuid.New(), Operator: request.Operator, Reason: request.Reason},
			ops.ErrReorgCaseNotFound},
	} {
		if _, err := f.supersede(t, refused.request); !errors.Is(err, refused.want) {
			t.Fatalf("door on %+v = %v, want %v", refused.request, err, refused.want)
		}
	}
	if got := f.reorgCase(t); got != "open frozen=1" {
		t.Fatalf("a refused door left the case %q", got)
	}

	ended, err := f.supersede(t, request)
	if err != nil {
		t.Fatalf("end the reorg case: %v", err)
	}
	if got, want := f.reorgCase(t), "resolved closed_by_operator by admin_user:owner@example.test frozen=0"; got != want {
		t.Fatalf("the reorg case is %q, want %q", got, want)
	}
	if ended.CaseID != request.CaseID || ended.WithdrawalID != f.withdrawalID || ended.TxHash != prepared.TxHash ||
		f.text(t, `SELECT metadata->>'reason' FROM audit_events WHERE id = ?`, ended.AuditEventID) != request.Reason {
		t.Fatalf("the door answered %+v", ended)
	}
	if got := f.text(t, `SELECT request_id || ' ' || host(source_ip) || ' ' || user_agent FROM audit_events WHERE id = ?`,
		ended.AuditEventID); got != "door-request-1 203.0.113.5 fiatless-cli/1.0" {
		t.Fatalf("the door's audit row names %q, want the request, its peer and its user agent", got)
	}
	if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "broadcast" ||
		f.activeHolds(t) != 2 {
		t.Fatalf("the payout is %s with %d holds, want broadcast with both", got, f.activeHolds(t))
	}
	if _, err := f.supersede(t, request); !errors.Is(err, ops.ErrReorgCaseResolved) {
		t.Fatalf("a second door on the case = %v, want ErrReorgCaseResolved", err)
	}

	f.asRuntime(t, node, func(_ *Store, worker *Worker) { f.cycle(t, worker, 1) })
	if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, other); got != "broadcast" || node.sent != 1 {
		t.Fatalf("the payout behind is %s after %d sends, want sent", got, node.sent)
	}
}

// One fork can orphan several payouts: the account they share thaws only with the last case that fenced it.
func TestASharedAccountThawsOnlyWithTheLastReorgCase(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	first := f.signAccepted(t, time.Hour)
	f.seedPayout(t, f.assetID, "1.5")
	second := f.signAccepted(t, time.Hour)
	f.reorgOut(t, first.TxHash)
	f.reorgOut(t, second.TxHash)

	if _, err := f.supersede(t, f.reorgCaseRequest(t, first.WithdrawalID)); err != nil {
		t.Fatalf("end the first reorg case: %v", err)
	}
	if got, want := f.reorgCase(t), "resolved closed_by_operator by admin_user:owner@example.test frozen=1"; got != want {
		t.Fatalf("the first case is %q, want %q while the second still owns the account", got, want)
	}
	if _, err := f.supersede(t, f.reorgCaseRequest(t, second.WithdrawalID)); err != nil {
		t.Fatalf("end the second reorg case: %v", err)
	}
	if got := f.scalar(t, `SELECT count(*) FROM ledger_accounts WHERE blockchain_id = ? AND status = 'frozen'`,
		f.blockchainID); got != 0 {
		t.Fatalf("%d accounts still frozen after the last case ended", got)
	}
}

// A settled payout's reversal credits would turn spendable while its bytes may land again, and bytes back on chain
// end their case by reappearing: neither is superseded.
func TestTheReorgCaseDoorLeavesWhatOnlyAReappearanceEnds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, refusal string
		reorg         func(*testing.T, adoptionFixture, PreparedTransaction)
	}{
		{"a settled payout", "a settled payout's reorg case ends only when its transaction confirms again",
			func(t *testing.T, f adoptionFixture, prepared PreparedTransaction) {
				f.observeInclusion(t, prepared.TxHash, 420_000)
				if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
					t.Fatalf("settle the payout: %v", err)
				}
				f.reverse(t, prepared.TxHash)
			}},
		{"bytes back on chain", "a reorg case whose transaction is back on chain ends by its reappearance",
			func(t *testing.T, f adoptionFixture, prepared PreparedTransaction) {
				f.reorgOut(t, prepared.TxHash)
				mustExec(t, f.db, `
					UPDATE chain_transactions AS transaction
					   SET state = 'detected', inclusion_block_id = block.id, inclusion_position = block.position,
					       inclusion_block_hash = block.block_hash, scanner_stale = false,
					       reverted_at = NULL, updated_at = clock_timestamp()
					  FROM chain_blocks AS block
					 WHERE transaction.tx_hash = ? AND block.blockchain_id = transaction.blockchain_id
					   AND block.position = 1`, prepared.TxHash)
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			tc.reorg(t, f, f.signAccepted(t, time.Hour))
			_, err := f.supersede(t, f.reorgCaseRequest(t, f.withdrawalID))
			if tc.name == "a settled payout" {
				// Its window is open, so the door says to wait for the proof; the schema refuses the case itself.
				if !errors.Is(err, ops.ErrReorgedPayoutMayLand) {
					t.Fatalf("the door = %v, want ErrReorgedPayoutMayLand", err)
				}
				err = f.db.Transaction(func(tx *gorm.DB) error {
					_, err := outbound.SupersedeReorgCase(tx, f.withdrawalID, outbound.Supersession{
						ActorType: "admin_user", Actor: "owner@example.test", Code: ops.ReorgCaseClosedCode, Reason: "x",
					})
					return err
				})
			}
			testutil.RequireRefusal(t, err, "23514", tc.refusal, "end "+tc.name+"'s reorg case")
			if got := f.reorgCase(t); got != "open frozen=1" {
				t.Fatalf("a refused door left the case %q", got)
			}
		})
	}
}

// Written by hand, a supersession must still name its code, and leave no freeze behind.
func TestASupersededReorgCaseNamesWhyAndThawsWhatItFroze(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	prepared := f.signAccepted(t, time.Hour)
	f.reorgOut(t, prepared.TxHash)
	resolveAs := func(reappeared bool, code any) error {
		return f.db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(`
				UPDATE outbound_canonical_reorg_cases
				   SET status = 'resolved', resolved_at = clock_timestamp(), updated_at = clock_timestamp(),
				       reappeared_at = CASE WHEN ? THEN clock_timestamp() END, superseded_reason_code = ?
				 WHERE withdrawal_id = ?`, reappeared, code, f.withdrawalID).Error
		})
	}
	resolve := func(code any) error { return resolveAs(false, code) }
	testutil.RequireRefusal(t, resolve(nil), "23514", "invalid outbound canonical reorg status transition open -> resolved",
		"resolve a case that neither reappeared nor was superseded")
	testutil.RequireRefusal(t, resolve("Not a code"), "23514", "ck_outbound_canonical_reorg_case_lifecycle",
		"supersede under a malformed code")
	testutil.RequireRefusal(t, resolveAs(true, "closed_by_operator"), "23514",
		"ck_outbound_canonical_reorg_case_lifecycle", "supersede a case that reappeared")
	testutil.RequireRefusal(t, resolve("closed_by_operator"), "55000",
		"a resolved canonical reorg case must thaw the accounts only it froze", "supersede and keep the freeze")
	if got := f.reorgCase(t); got != "open frozen=1" {
		t.Fatalf("a refused supersession left the case %q", got)
	}
}
