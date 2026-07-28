package solanaoutbound

import (
	"context"
	"errors"
	"testing"
)

// A Solana transaction that FAILS is not a transaction that never happened. It
// was included in a block, it burned its signature fee, and every instruction it
// carried was rolled back — so the transfer delivered nothing and any account it
// would have created was never created.
//
// The lane used to claim `succeeded IS NOT NULL` and then march every candidate
// to `confirmed`. Migration 59 refused that, which is the only reason no money
// was mis-posted, but the refusal arrived as a constraint violation that rolled
// the entire settlement back: the withdrawal stayed claimable with its holds
// active, and the settlement task errored on every cycle forever.

// settled drives one withdrawal to a landed transaction and settles it. rent is
// what the destination's token account cost, and zero when it already existed or
// the withdrawal is native. succeeded is the verdict the chain reports.
func (f *fixture) settled(t *testing.T, rent int64, succeeded bool) PreparedTransaction {
	t.Helper()
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(),
		execution.Lease, f.signer, f.splRequest(100_000, 100_100, rent))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAccepted, "sig", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if succeeded {
		f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
	} else {
		f.observeFailedInclusion(t, prepared.TxHash, prepared.FeeLamports)
	}
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle: %v", err)
	}
	return prepared
}

// assertFeeOnlySettlement is the whole shape of a failed inclusion: the fee is
// consumed because it was really burned, every other hold is released because
// nothing else was spent, and the withdrawal is terminally failed with the one
// failure code migration 45's fee branch admits.
func (f *fixture) assertFeeOnlySettlement(t *testing.T, releasedHolds string) {
	t.Helper()
	if got := f.status(t); got != "failed" {
		t.Fatalf("withdrawal is %s after a failed inclusion, want failed", got)
	}
	if got := f.scalar(t, `
		SELECT failure_code || ' retryable=' || failure_retryable::text
		  FROM withdrawals WHERE id = ?
	`, f.withdrawalID); got != "protocol_execution_failed retryable=false" {
		t.Fatalf("failure = %q, want protocol_execution_failed and not retryable", got)
	}
	// The fee, and ONLY the fee. A principal posting would debit the customer in
	// full for a transfer that delivered nothing.
	if got := f.scalar(t, `
		SELECT COALESCE(string_agg(role || '=' || amount::text, ',' ORDER BY role), '<none>')
		  FROM project_asset_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "network_fee=0.000005" {
		t.Fatalf("settlement postings = %s, want the network fee alone", got)
	}
	if got := f.scalar(t, `
		SELECT COALESCE(string_agg(purpose, ',' ORDER BY purpose), '<none>')
		  FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'released'
		   AND release_reason_code = 'protocol_execution_failed'
	`, f.withdrawalID); got != releasedHolds {
		t.Fatalf("released holds = %s, want %s", got, releasedHolds)
	}
	// Nothing is left active: an active hold is subtracted from the project's
	// spendable balance forever.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "0" {
		t.Fatalf("active holds = %s after a terminal settlement, want none", got)
	}
	// And the outcome was announced. A failed withdrawal that emits nothing looks
	// exactly like one still in flight, and nothing later will emit it instead —
	// `failed` is terminal.
	if got := f.scalar(t, `
		SELECT COALESCE((SELECT event_type FROM outbox_events
		  WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?::text
		    AND event_type IN ('withdrawal.confirmed', 'withdrawal.failed',
		                       'withdrawal.attempts_exhausted')), '<none>')
	`, f.withdrawalID); got != "withdrawal.failed" {
		t.Fatalf("terminal event = %s, want withdrawal.failed", got)
	}
}

// TestAFailedNativeSolanaInclusionSettlesTheFeeAlone.
func TestAFailedNativeSolanaInclusionSettlesTheFeeAlone(t *testing.T) {
	f := newFixture(t)
	f.settled(t, 0, false)
	f.assertFeeOnlySettlement(t, "principal")

	// Terminal means terminal: nothing claims it again, so the lane cannot spin.
	if err := f.store.SettleNext(context.Background(), "settler-1"); !errors.Is(err, ErrStillLive) {
		t.Fatalf("a settled failure was claimable again: %v", err)
	}
}

// TestAFailedSPLInclusionReleasesItsRentToo.
//
// This is the case with no equivalent on any other chain. A rent-bearing SPL
// withdrawal holds THREE amounts, and the third one funds an account that a
// failed transaction never created: Solana rolls every instruction back, so the
// idempotent create is reverted with the transfer and those lamports are still
// in the treasury. Posting them would state a treasury balance lower than the
// chain's, by the rent of every account this system tried and failed to open.
func TestAFailedSPLInclusionReleasesItsRentToo(t *testing.T) {
	f := newSPLFixture(t)
	f.settled(t, destinationRentLamports, false)
	f.assertFeeOnlySettlement(t, "account_rent,principal")
}

// TestAFailedSPLInclusionToAnExistingAccountHoldsNoRent covers the other half of
// the SPL shape: the destination already held the mint, so there are two holds
// rather than three and only the principal comes back.
func TestAFailedSPLInclusionToAnExistingAccountHoldsNoRent(t *testing.T) {
	f := newSPLFixture(t)
	f.settled(t, 0, false)
	f.assertFeeOnlySettlement(t, "principal")
}

// TestASucceededSolanaInclusionStillConfirms is the other side of the verdict,
// stated so a fix that made every inclusion fail would be caught here rather
// than by a reviewer.
func TestASucceededSolanaInclusionStillConfirms(t *testing.T) {
	f := newFixture(t)
	f.settled(t, 0, true)
	if got := f.status(t); got != "confirmed" {
		t.Fatalf("withdrawal is %s after a successful inclusion, want confirmed", got)
	}
	if got := f.scalar(t, `
		SELECT COALESCE(string_agg(role, ',' ORDER BY role), '<none>')
		  FROM project_asset_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "network_fee,principal" {
		t.Fatalf("settlement postings = %s, want the principal and the fee", got)
	}
	if got := f.scalar(t, `
		SELECT COALESCE((SELECT event_type FROM outbox_events
		  WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?::text
		    AND event_type IN ('withdrawal.confirmed', 'withdrawal.failed',
		                       'withdrawal.attempts_exhausted')), '<none>')
	`, f.withdrawalID); got != "withdrawal.confirmed" {
		t.Fatalf("terminal event = %s, want withdrawal.confirmed", got)
	}
}

// TestTheDatabaseRefusesAPrincipalPostingOnAFailedWithdrawal.
//
// The release above is this lane's decision, and a lane's decision is not a
// guarantee. What makes it one is migration 45: its principal branch requires
// withdrawal_status = 'confirmed', so a principal debit against a failed
// withdrawal is refused at COMMIT no matter what any worker intends.
func TestTheDatabaseRefusesAPrincipalPostingOnAFailedWithdrawal(t *testing.T) {
	f := newFixture(t)
	f.settled(t, 0, false)

	accountID := f.scalar(t, `
		SELECT id::text FROM project_asset_accounts
		 WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id = ?
	`, defaultProjectID, f.blockchainID, f.assetID)
	err := f.db.Exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, withdrawal_id,
			created_by, effective_at
		) VALUES (gen_random_uuid(), ?::uuid, ?, ?, ?, 'debit', 2.5::numeric, '2.5',
			'principal', 'withdrawal_settlement', ?, 'settler-1', clock_timestamp())`,
		accountID, defaultProjectID, f.blockchainID, f.assetID, f.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "must match one confirmed withdrawal")
}

// TestTheDatabaseRefusesARentPostingOnAFailedWithdrawal is the same argument for
// the third hold, and it needs its own branch: migration 59's rent arm demands a
// confirmed, SUCCESSFUL withdrawal, which is what stops the rent of an account
// that was never opened from reaching the ledger.
func TestTheDatabaseRefusesARentPostingOnAFailedWithdrawal(t *testing.T) {
	f := newSPLFixture(t)
	f.settled(t, destinationRentLamports, false)

	accountID := f.scalar(t, `
		SELECT id::text FROM project_asset_accounts
		 WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id = ?
	`, defaultProjectID, f.blockchainID, f.nativeAssetID)
	err := f.db.Exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, withdrawal_id,
			created_by, effective_at
		) VALUES (gen_random_uuid(), ?::uuid, ?, ?, ?, 'debit', 0.00203928::numeric,
			'0.00203928', 'rent', 'withdrawal_settlement', ?, 'settler-1',
			clock_timestamp())`,
		accountID, defaultProjectID, f.blockchainID, f.nativeAssetID,
		f.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "rent settlement requires a confirmed successful withdrawal")
}
