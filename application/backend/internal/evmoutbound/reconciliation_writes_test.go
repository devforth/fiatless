package evmoutbound

import (
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type sharedWrite struct {
	name string
	rows int64
	run  func(*gorm.DB) *gorm.DB
}

// Each write moves the row its own fences name, once, and none when a single fence is another's. The callers check the
// same facts before they write, so only a direct call shows a fence missing from the statement.
func requireFencedWrites(t *testing.T, db *gorm.DB, writes []sharedWrite) {
	t.Helper()
	for _, write := range writes {
		tx := db.Begin()
		result := write.run(tx)
		if result.Error != nil || result.RowsAffected != write.rows {
			t.Errorf("%s: moved %d rows, want %d: %v", write.name, result.RowsAffected, write.rows, result.Error)
		}
		if write.rows == 1 {
			if again := write.run(tx); again.Error != nil || again.RowsAffected != 0 {
				t.Errorf("%s, again: moved %d rows, want none: %v", write.name, again.RowsAffected, again.Error)
			}
		}
		tx.Rollback()
	}
}

func TestAReconciledBroadcastWriteMovesOnlyTheRowItsFencesName(t *testing.T) {
	t.Parallel()
	fixture, _, prepared := claimAndPrepareReconciliationRebroadcast(t, "reconciled-writes")
	now, other := databaseTime(t, fixture.db), uuid.New()
	fence := prepared.WithdrawalFencingToken
	nonce := func(allocation, withdrawal, network uuid.UUID, fence int64) func(*gorm.DB) *gorm.DB {
		return func(tx *gorm.DB) *gorm.DB {
			return markReconciledNonceBroadcast(tx, allocation, withdrawal, network, fence, now)
		}
	}
	withdrawal := func(id, network, asset uuid.UUID, fence int64) func(*gorm.DB) *gorm.DB {
		return func(tx *gorm.DB) *gorm.DB {
			return markReconciledWithdrawalBroadcast(tx, id, network, asset, fence, prepared.TxHash, now)
		}
	}
	requireFencedWrites(t, fixture.db, []sharedWrite{
		{"nonce", 1, nonce(prepared.NonceAllocationID, prepared.WithdrawalID, prepared.BlockchainID, fence)},
		{"nonce of another allocation", 0, nonce(other, prepared.WithdrawalID, prepared.BlockchainID, fence)},
		{"nonce of another withdrawal", 0, nonce(prepared.NonceAllocationID, other, prepared.BlockchainID, fence)},
		{"nonce on another network", 0, nonce(prepared.NonceAllocationID, prepared.WithdrawalID, other, fence)},
		{"nonce under a stale fence", 0,
			nonce(prepared.NonceAllocationID, prepared.WithdrawalID, prepared.BlockchainID, fence-1)},
		{"withdrawal", 1, withdrawal(prepared.WithdrawalID, prepared.BlockchainID, fixture.tokenAssetID, fence)},
		{"another withdrawal", 0, withdrawal(other, prepared.BlockchainID, fixture.tokenAssetID, fence)},
		{"withdrawal on another network", 0, withdrawal(prepared.WithdrawalID, other, fixture.tokenAssetID, fence)},
		{"withdrawal of another asset", 0,
			withdrawal(prepared.WithdrawalID, prepared.BlockchainID, fixture.nativeAssetID, fence)},
		{"withdrawal under a stale fence", 0,
			withdrawal(prepared.WithdrawalID, prepared.BlockchainID, fixture.tokenAssetID, fence-1)},
	})
}

func TestAFirstSendsWriteMovesOnlyTheRowItsFencesName(t *testing.T) {
	t.Parallel()
	fixture, prepared := seedPreparedReconciliationBase(t)
	now, other := databaseTime(t, fixture.db), uuid.New()
	fence := prepared.AllocationFencingToken
	nonce := func(allocation, state, withdrawal uuid.UUID, fence int64) func(*gorm.DB) *gorm.DB {
		return func(tx *gorm.DB) *gorm.DB {
			return requireNonceReconciliation(tx, allocation, state, withdrawal, fence, now)
		}
	}
	code := "provider_timeout"
	attempt := func(change func(*PreparedSignedAttempt)) func(*gorm.DB) *gorm.DB {
		changed := prepared
		change(&changed)
		return func(tx *gorm.DB) *gorm.DB {
			return closeInitialBroadcastAttempt(tx, changed, "ambiguous", nil, &code,
				broadcastAttemptAmbiguousSafeContext, now)
		}
	}
	requireFencedWrites(t, fixture.db, []sharedWrite{
		{"nonce", 1, nonce(prepared.NonceAllocationID, prepared.NonceStateID, prepared.WithdrawalID, fence)},
		{"nonce of another allocation", 0, nonce(other, prepared.NonceStateID, prepared.WithdrawalID, fence)},
		{"nonce of another account", 0, nonce(prepared.NonceAllocationID, other, prepared.WithdrawalID, fence)},
		{"nonce of another withdrawal", 0, nonce(prepared.NonceAllocationID, prepared.NonceStateID, other, fence)},
		{"nonce under a stale fence", 0,
			nonce(prepared.NonceAllocationID, prepared.NonceStateID, prepared.WithdrawalID, fence-1)},
		{"attempt", 1, attempt(func(*PreparedSignedAttempt) {})},
		{"another attempt", 0, attempt(func(p *PreparedSignedAttempt) { p.BroadcastAttemptID = other })},
		{"attempt of other bytes", 0, attempt(func(p *PreparedSignedAttempt) { p.SignedTransactionIntentID = other })},
		{"attempt of another withdrawal", 0, attempt(func(p *PreparedSignedAttempt) { p.WithdrawalID = other })},
		{"attempt under another token", 0, attempt(func(p *PreparedSignedAttempt) { p.BroadcastAttemptToken = other })},
	})
}

func TestARunningCaseMovesOnlyUnderItsOwnLiveLease(t *testing.T) {
	t.Parallel()
	fixture, _, prepared := claimAndPrepareReconciliationRebroadcast(t, "running-case-writes")
	now := databaseTime(t, fixture.db)
	caseID, owner, fence := prepared.CaseID, prepared.Owner, prepared.ReconciliationFencingToken
	for name, write := range map[string]func(tx *gorm.DB, caseID uuid.UUID, owner string, fence int64) *gorm.DB{
		"resolve": func(tx *gorm.DB, caseID uuid.UUID, owner string, fence int64) *gorm.DB {
			return resolveRunningReconciliationCase(tx, caseID, owner, fence, observedReconciliationResolutionCode, now)
		},
		"retry": func(tx *gorm.DB, caseID uuid.UUID, owner string, fence int64) *gorm.DB {
			return retryRunningReconciliation(tx, caseID, owner, fence, 0, time.Minute, "still_unknown", now)
		},
		"escalate": func(tx *gorm.DB, caseID uuid.UUID, owner string, fence int64) *gorm.DB {
			return escalateRunningReconciliation(tx, caseID, owner, fence, "still_unknown", reconciliationExhaustedCode, now)
		},
	} {
		requireFencedWrites(t, fixture.db, []sharedWrite{
			{name, 1, func(tx *gorm.DB) *gorm.DB { return write(tx, caseID, owner, fence) }},
			{name + " another case", 0, func(tx *gorm.DB) *gorm.DB { return write(tx, uuid.New(), owner, fence) }},
			{name + " as another worker", 0, func(tx *gorm.DB) *gorm.DB { return write(tx, caseID, "another", fence) }},
			{name + " under a stale fence", 0, func(tx *gorm.DB) *gorm.DB { return write(tx, caseID, owner, fence+1) }},
			{name + " once the lease lapsed", 0, func(tx *gorm.DB) *gorm.DB {
				rewriteRunningCase(t, tx, caseID, lapsedLease)
				return write(tx, caseID, owner, fence)
			}},
		})
	}
}

func TestAResendsAttemptClosesOnlyWhileItsWorkerHoldsTheCase(t *testing.T) {
	t.Parallel()
	fixture, _, prepared := claimAndPrepareReconciliationRebroadcast(t, "resend-attempt-writes")
	now, other := databaseTime(t, fixture.db), uuid.New()
	finish := func(change func(*PreparedReconciliationRebroadcast)) func(*gorm.DB) *gorm.DB {
		changed := prepared
		change(&changed)
		return func(tx *gorm.DB) *gorm.DB {
			return finishReconciliationRebroadcastAttempt(tx, changed, "accepted", &prepared.TxHash, nil,
				reconciliationRebroadcastAcceptedContext, now)
		}
	}
	held := finish(func(*PreparedReconciliationRebroadcast) {})
	heldAfter := func(set string) func(*gorm.DB) *gorm.DB {
		return func(tx *gorm.DB) *gorm.DB {
			rewriteRunningCase(t, tx, prepared.CaseID, set)
			return held(tx)
		}
	}
	requireFencedWrites(t, fixture.db, []sharedWrite{
		{"attempt", 1, held},
		{"another attempt", 0, finish(func(p *PreparedReconciliationRebroadcast) { p.BroadcastAttemptID = other })},
		{"under another token", 0, finish(func(p *PreparedReconciliationRebroadcast) { p.BroadcastAttemptToken = other })},
		{"of other bytes", 0, finish(func(p *PreparedReconciliationRebroadcast) { p.SignedTransactionIntentID = other })},
		{"of another case", 0, finish(func(p *PreparedReconciliationRebroadcast) { p.CaseID = other })},
		{"under a stale fence", 0, finish(func(p *PreparedReconciliationRebroadcast) { p.ReconciliationFencingToken++ })},
		{"once the case's lease lapsed", 0, heldAfter(lapsedLease)},
		{"once another worker holds the case", 0, heldAfter("lease_owner = 'another'")},
		{"once the case was claimed again", 0, heldAfter("lease_fencing_token = lease_fencing_token + 1")},
	})
}

const lapsedLease = `lease_acquired_at = lease_acquired_at - INTERVAL '1 hour',
	lease_expires_at = lease_expires_at - INTERVAL '1 hour'`

// The case's guard refuses each of these outside a claim, so they are written with the triggers off, in tx alone.
func rewriteRunningCase(t *testing.T, tx *gorm.DB, caseID uuid.UUID, set string) {
	t.Helper()
	testutil.MustExec(t, tx, `ALTER TABLE outbound_reconciliation_cases DISABLE TRIGGER USER`)
	written := tx.Exec(`UPDATE outbound_reconciliation_cases SET `+set+` WHERE id = ? AND status = 'running'`, caseID)
	if written.Error != nil || written.RowsAffected != 1 {
		t.Fatalf("rewrite the running case: %d rows, %v", written.RowsAffected, written.Error)
	}
	testutil.MustExec(t, tx, `ALTER TABLE outbound_reconciliation_cases ENABLE TRIGGER USER`)
}

// The schema refunds a send refused unsent (an earlier release's) only beside the attempt that recorded that refusal.
func TestTheSchemaRefundsARefusedSendOnlyUnderItsOwnRecordedRefusal(t *testing.T) {
	t.Parallel()
	const refusal = "reconciliation attempt count may change only on a fenced claim or exact no-send deferral"
	for name, tc := range map[string]struct {
		attempt, refunded string
		refused           bool
	}{
		"its own":              {attempt: "canonical_send_deferred", refunded: "canonical_send_deferred"},
		"another than its own": {attempt: "canonical_send_deferred", refunded: "ledger_insolvent", refused: true},
		"a code that is no refusal": {attempt: reconciliationObservedMismatchCode,
			refunded: reconciliationObservedMismatchCode, refused: true},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, _, prepared := claimAndPrepareReconciliationRebroadcast(t, "refund-probe")
			now := databaseTime(t, fixture.db)
			if closed := finishReconciliationRebroadcastAttempt(fixture.db, prepared, "rejected", nil, &tc.attempt,
				`{"exact_persisted_bytes":true,"network_send_attempted":false,"phase":"canonical_send_deferred"}`,
				now); closed.Error != nil || closed.RowsAffected != 1 {
				t.Fatalf("close the refused send: %d rows, %v", closed.RowsAffected, closed.Error)
			}
			err := retryRunningReconciliation(fixture.db, prepared.CaseID, prepared.Owner,
				prepared.ReconciliationFencingToken, 1, time.Hour, tc.refunded, now).Error
			if tc.refused {
				testutil.RequireRefusal(t, err, "23514", refusal, "refund as "+name)
			} else if err != nil {
				t.Fatalf("the refund was refused: %v", err)
			}
		})
	}
}
