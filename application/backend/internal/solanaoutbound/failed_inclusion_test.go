package solanaoutbound

import (
	"context"
	"errors"
	"testing"
)

// A failed Solana transaction was included and burned its fee, but every instruction rolled back.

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
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "0" {
		t.Fatalf("active holds = %s after a terminal settlement, want none", got)
	}
	if got := f.scalar(t, `
		SELECT COALESCE((SELECT event_type FROM outbox_events
		  WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?::text
		    AND event_type IN ('withdrawal.confirmed', 'withdrawal.failed',
		                       'withdrawal.attempts_exhausted')), '<none>')
	`, f.withdrawalID); got != "withdrawal.failed" {
		t.Fatalf("terminal event = %s, want withdrawal.failed", got)
	}
}

func TestAFailedNativeSolanaInclusionSettlesTheFeeAlone(t *testing.T) {
	f := newFixture(t)
	f.settled(t, 0, false)
	f.assertFeeOnlySettlement(t, "principal")

	if err := f.store.SettleNext(context.Background(), "settler-1"); !errors.Is(err, ErrStillLive) {
		t.Fatalf("a settled failure was claimable again: %v", err)
	}
}

// The failed transaction's create rolled back too, so its rent never left the treasury.
func TestAFailedSPLInclusionReleasesItsRentToo(t *testing.T) {
	f := newSPLFixture(t)
	f.settled(t, destinationRentLamports, false)
	f.assertFeeOnlySettlement(t, "account_rent,principal")
}

func TestAFailedSPLInclusionToAnExistingAccountHoldsNoRent(t *testing.T) {
	f := newSPLFixture(t)
	f.settled(t, 0, false)
	f.assertFeeOnlySettlement(t, "principal")
}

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

func TestTheDatabaseRefusesAPrincipalPostingOnAFailedWithdrawal(t *testing.T) {
	f := newFixture(t)
	f.settled(t, 0, false)

	accountID := f.scalar(t, `
		SELECT id::text FROM project_asset_accounts
		 WHERE blockchain_id = ? AND chain_asset_id = ?
	`, f.blockchainID, f.assetID)
	err := f.db.Exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, withdrawal_id,
			created_by, effective_at
		) VALUES (gen_random_uuid(), ?::uuid, ?, ?, 'debit', 2.5::numeric, '2.5',
			'principal', 'withdrawal_settlement', ?, 'settler-1', clock_timestamp())`,
		accountID, f.blockchainID, f.assetID, f.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "must match one confirmed withdrawal")
}

func TestTheDatabaseRefusesARentPostingOnAFailedWithdrawal(t *testing.T) {
	f := newSPLFixture(t)
	f.settled(t, destinationRentLamports, false)

	accountID := f.scalar(t, `
		SELECT id::text FROM project_asset_accounts
		 WHERE blockchain_id = ? AND chain_asset_id = ?
	`, f.blockchainID, f.nativeAssetID)
	err := f.db.Exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, withdrawal_id,
			created_by, effective_at
		) VALUES (gen_random_uuid(), ?::uuid, ?, ?, 'debit', 0.00203928::numeric,
			'0.00203928', 'rent', 'withdrawal_settlement', ?, 'settler-1',
			clock_timestamp())`,
		accountID, f.blockchainID, f.nativeAssetID,
		f.withdrawalID).Error
	assertPostgresRefusal(t, err, "23514", "rent settlement requires a confirmed successful withdrawal")
}
