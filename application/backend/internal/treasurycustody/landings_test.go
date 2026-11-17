package treasurycustody

import (
	"fmt"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Posting arms that never find a movement: these tests are about the payouts the evaluation waits for.
var quietPaths = Paths{
	Owned: func(scope string) string {
		return `SELECT effect.id AS effect_id, effect.chain_asset_id, effect.address, event.block_position
		          FROM chain_events AS event JOIN chain_effects AS effect ON effect.event_id = event.id
		         WHERE false AND ` + scope
	},
	Branch: func(scope string) string {
		return `SELECT NULL::uuid AS effect_id, NULL::uuid AS chain_asset_id, NULL::bigint AS inclusion_position,
		               false AS at_treasury
		          FROM chain_transactions AS transaction WHERE false AND ` + scope
	},
}

// A payout of the totals network, broadcast, and its signed transaction; its landing is written apart.
func (n *totalsNetwork) signPayout(t *testing.T, db *gorm.DB, asset uuid.UUID) (withdrawal uuid.UUID, hash string) {
	t.Helper()
	n.seq++
	withdrawal, hash = uuid.New(), fmt.Sprintf("%064x", 0x1a4d0000+n.seq)
	testutil.WithTriggersDisabled(t, db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, tx_hash, broadcast_at, requested_by)
			VALUES (?, ?, ?, 1, 'treasury', 1, '1', 'address', 'TTotalsPayoutDestination0000000001', 'normal',
			        'broadcast', NULL, ?, now(), 'landings-test')`, withdrawal, n.network, asset, hash)
	})
	testutil.WithTriggersDisabled(t, db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token, protocol,
				protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256, serializer,
				signer_key_reference, signer_key_version, signed_by, signed_at)
			VALUES (?, ?, ?, ?, 1, 1, 'tron', '{}', ?, '\x01', decode(?, 'hex'), 'test', 'key', 'v1', 'landings-test',
			        now())`, uuid.New(), withdrawal, n.network, asset, hash, hash)
	})
	return withdrawal, hash
}

// The payout's transaction lands in the block at position, confirmed.
func (n *totalsNetwork) land(t *testing.T, db *gorm.DB, hash string, position int64) uuid.UUID {
	t.Helper()
	landed := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, confirmation_mode, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale)
		VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true, ?, ?, 'count', 1, 1, 0, 100, ?, now(), now(), false)`,
		landed, n.network, hash, n.blocks[position], position, n.hash(position), n.policyID, n.policyVersion, position)
	return landed
}

func (n *totalsNetwork) waitsFor(t *testing.T, position int64) string {
	t.Helper()
	var reason string
	if err := n.db.Transaction(func(tx *gorm.DB) error {
		evaluation, err := Evaluate(tx, quietPaths, n.network, n.native, position, "")
		reason = evaluation.Reason
		return err
	}); err != nil {
		t.Fatalf("evaluate at %d: %v", position, err)
	}
	for _, check := range []string{"-- Payout landings the kept list", "-- Consolidation landings the kept list"} {
		var drifted []map[string]any
		if err := n.db.Raw(runbookSQL(t, check)).Scan(&drifted).Error; err != nil {
			t.Fatal(err)
		}
		if len(drifted) != 0 {
			t.Fatalf("the runbook's check %q lists %v", check, drifted)
		}
	}
	return reason
}

// The evaluation waits for a landed payout from the kept landings alone (migration 143), as it did from the history: one
// landed at or below the reading and not settled, unless the chain dropped it or failed it; one that landed after its
// payout failed needs a person; any asset's payout waits on the native reading, which pays its fee.
func TestAReadingWaitsForEachLandedPayoutUntilItSettles(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", "TLandingsTreasury000000000000000001", []string{"TLandingsDeposit00000000000000001"},
		"TLandingsStranger00000000000000001", 145)
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, next_position, allowlist_revision)
		VALUES (?, ?, 'live:tron:canonical:v1', 41, 1)`, uuid.New(), n.network)
	token := uuid.New()
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id)
		SELECT ?, blockchain_id, 'tron_trc20:TLandingsToken000000000000000001', 'tron_trc20', amount_model, decimals,
		       '{}', registered_revision, coin_id
		  FROM chain_assets WHERE id = ?`, token, n.native)

	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		payout, hash := n.signPayout(t, n.db, token)
		if got := n.waitsFor(t, 40); got != "" {
			t.Fatalf("a payout signed and not landed: reason %q, want none", got)
		}
		landed := n.land(t, runtime, hash, 20)
		if got := n.waitsFor(t, 20); got != ReasonPayoutUnsettled {
			t.Fatalf("a token payout landed at the reading: reason %q on the native reading, want %q", got,
				ReasonPayoutUnsettled)
		}
		if got := n.waitsFor(t, 19); got != "" {
			t.Fatalf("a payout landed above the reading: reason %q, want none", got)
		}
		testutil.MustExec(t, runtime, `
			UPDATE chain_transactions
			   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL, inclusion_block_hash = NULL,
			       current_confirmation_count = 0, remaining_confirmation_count = 1, progress_percent = 0,
			       required_position = NULL, confirmed_at = NULL, reverted_at = now()
			 WHERE id = ?`, landed)
		if got := n.waitsFor(t, 40); got != "" {
			t.Fatalf("a payout the chain dropped: reason %q, want none", got)
		}
		testutil.MustExec(t, n.db, `DELETE FROM chain_transactions WHERE id = ?`, landed)
		landed = n.land(t, runtime, hash, 25)
		if got := n.waitsFor(t, 30); got != ReasonPayoutUnsettled {
			t.Fatalf("a payout landed again: reason %q, want %q", got, ReasonPayoutUnsettled)
		}
		testutil.MustExec(t, runtime, `
			INSERT INTO project_asset_postings (
				id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
				source_type, withdrawal_id, created_by, effective_at)
			VALUES (gen_random_uuid(), ?, ?, ?, 'debit', 1, '1', 'network_fee', 'withdrawal_settlement', ?,
			        'landings-test', now())`, n.account, n.network, n.native, payout)
		if got := n.waitsFor(t, 40); got != "" {
			t.Fatalf("a settled payout: reason %q, want none", got)
		}

		// Landed before its intent was written, as a recovery writes one: found by its hash.
		failed := uuid.New()
		failedHash := fmt.Sprintf("%064x", 0xfa11ed)
		n.land(t, runtime, failedHash, 30)
		testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id, allowlist_revision, source, amount, raw_amount, destination_type,
					destination_address, fee_policy, status, next_attempt_at, failure_code, failure_message,
					failure_retryable, completed_at, requested_by)
				VALUES (?, ?, ?, 1, 'treasury', 1, '1', 'address', 'TTotalsPayoutDestination0000000001', 'normal',
				        'failed', NULL, 'attempts_exhausted', 'it failed', false, now(), 'landings-test')`,
				failed, n.network, n.native)
		})
		testutil.WithTriggersDisabled(t, n.db, "signed_transaction_intents", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				INSERT INTO signed_transaction_intents (
					id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token,
					protocol, protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256, serializer,
					signer_key_reference, signer_key_version, signed_by, signed_at)
				VALUES (gen_random_uuid(), ?, ?, ?, 1, 1, 'tron', '{}', ?, '\x02', decode(?, 'hex'), 'test', 'key', 'v1',
				        'landings-test', now())`, failed, n.network, n.native, failedHash, failedHash)
		})
		if got := n.waitsFor(t, 30); got != ReasonPayoutLandedAfterFailure {
			t.Fatalf("a payout that landed after it failed: reason %q, want %q", got, ReasonPayoutLandedAfterFailure)
		}
		testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE withdrawals SET failure_code = 'protocol_execution_failed' WHERE id = ?`,
				failed)
		})
		if got := n.waitsFor(t, 30); got != "" {
			t.Fatalf("a payout the chain failed: reason %q, want none", got)
		}

		// A transaction whose hash a writer changed past its guard leaves the payout it no longer names.
		_, renamed := n.signPayout(t, n.db, n.native)
		renamedLanding := n.land(t, runtime, renamed, 35)
		if got := n.waitsFor(t, 40); got != ReasonPayoutUnsettled {
			t.Fatalf("a native payout landed: reason %q, want %q", got, ReasonPayoutUnsettled)
		}
		testutil.WithTriggersDisabled(t, n.db, "chain_transactions", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE chain_transactions SET tx_hash = upper(tx_hash) WHERE id = ?`,
				renamedLanding)
		})
		if got := n.waitsFor(t, 40); got != "" {
			t.Fatalf("a landing no payout names: reason %q, want none", got)
		}
	})
}
