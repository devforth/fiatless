package tronoutbound

import (
	"context"
	"testing"

	"github.com/google/uuid"
)

// TestAWithdrawalTheProjectCannotCoverFailsOnItsFirstAttempt.
//
// The reservation fence refuses a withdrawal the project's confirmed balance
// cannot cover (SQLSTATE 23514, "insufficient confirmed project asset balance
// for reservation"). Until 2026-09-14 this lane answered that refusal exactly
// like a node outage -- release the claim as "signing_failed" and try again --
// so a 12 TRX payout on a fresh install spent six of its ten attempts in two
// minutes, showed "queued" to the API consumer the whole time, and was about
// to be closed as attempts_exhausted with no mention of money. The EVM lane
// had classified the same fence since it was written. A balance the project
// does not have is not a delivery that failed: the withdrawal fails at once,
// by name, on its first and only attempt, and its holds are released.
func TestAWithdrawalTheProjectCannotCoverFailsOnItsFirstAttempt(t *testing.T) {
	fixture := newAdoptionFixture(t)
	// The fixture posts 100 TRX to the project and queues 2.5. The withdrawal
	// is immutable once queued, so take the money away instead: a 100 TRX
	// debit posting nets the project's confirmed balance to zero.
	debitAudit := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO audit_events (
			id, project_id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at
		) SELECT ?, project_id, 'system', 'tron-adoption-test', 'tron.balance.drain',
			'project_asset_account', project_asset_account_id::text, '{}'::jsonb, now(), now()
		  FROM project_asset_postings WHERE blockchain_id = ? AND direction = 'credit'`,
		debitAudit, fixture.blockchainID)
	mustExec(t, fixture.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		)
		SELECT gen_random_uuid(), project_asset_account_id, project_id, blockchain_id,
		       chain_asset_id, 'debit', amount, raw_amount, role, source_type, ?,
		       created_by, now(), now()
		  FROM project_asset_postings
		 WHERE blockchain_id = ? AND direction = 'credit'`, debitAudit, fixture.blockchainID)

	if err := fixture.workerWith(t, stubNode{}).ProcessNext(context.Background()); err != nil {
		t.Fatalf("ProcessNext() = %v, want the refusal handled, not returned", err)
	}

	var row struct {
		Status       string  `gorm:"column:status"`
		FailureCode  *string `gorm:"column:failure_code"`
		Retryable    *bool   `gorm:"column:failure_retryable"`
		LastError    *string `gorm:"column:last_error"`
		AttemptCount int     `gorm:"column:attempt_count"`
		Completed    bool    `gorm:"column:completed"`
		Leased       bool    `gorm:"column:leased"`
		ActiveHolds  int     `gorm:"column:active_holds"`
	}
	if err := fixture.db.Raw(`
		SELECT status, failure_code, failure_retryable, last_error, attempt_count,
		       completed_at IS NOT NULL AS completed,
		       lease_owner IS NOT NULL AS leased,
		       (SELECT count(*) FROM withdrawal_reservations r
		         WHERE r.withdrawal_id = w.id AND r.status = 'active') AS active_holds
		  FROM withdrawals w WHERE id = ?`, fixture.withdrawalID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	if row.Status != "failed" || row.FailureCode == nil || *row.FailureCode != "insufficient_balance" ||
		row.Retryable == nil || *row.Retryable || row.LastError == nil || *row.LastError != "insufficient_balance" {
		t.Fatalf("withdrawal = %+v, want failed/insufficient_balance/not retryable", row)
	}
	if row.AttemptCount != 1 || !row.Completed || row.Leased || row.ActiveHolds != 0 {
		t.Fatalf("withdrawal = %+v, want one attempt, completed, no lease, no active holds", row)
	}
}
