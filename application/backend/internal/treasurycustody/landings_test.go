package treasurycustody

import (
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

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
				id, blockchain_id, chain_asset_id, amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, tx_hash, broadcast_at, requested_by, external_id)
			VALUES (?, ?, ?, 1, 'address', 'TTotalsPayoutDestination0000000001', 'normal',
			        'broadcast', NULL, ?, now(), 'landings-test', gen_random_uuid()::text)`, withdrawal, n.network, asset, hash)
	})
	n.sign(t, db, withdrawal, asset, hash)
	return withdrawal, hash
}

// The withdrawal's signed transaction, written past its lease.
func (n *totalsNetwork) sign(t *testing.T, db *gorm.DB, withdrawal, asset uuid.UUID, hash string) {
	t.Helper()
	testutil.WithTriggersDisabled(t, db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token, protocol,
				protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256,
				signer_key_reference, signed_by, signed_at, tron_expiration)
			VALUES (?, ?, ?, ?, 1, 1, 'tron', '{}', ?, '\x01', decode(?, 'hex'), 'key', 'landings-test',
			        now(), now())`, uuid.New(), withdrawal, n.network, asset, hash, hash)
	})
}

// The payout's transaction lands in the block at position, confirmed.
func (n *totalsNetwork) land(t *testing.T, db *gorm.DB, hash string, position int64) uuid.UUID {
	t.Helper()
	landed := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position, confirmed_at,
			confirmation_calculated_at, scanner_stale)
		VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true, ?, ?, 1, 1, 0, 100, ?, now(), now(), false)`,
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
	return reason
}

// The evaluation waits for a payout landed at or below the reading and not settled, unless the chain dropped it; one that
// paid after its payout failed, however long ago and however it failed, needs a person's acknowledgement; any asset's
// payout waits on the native reading, which pays its fee.
func TestAReadingWaitsForEachLandedPayoutUntilItSettles(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", "TLandingsTreasury000000000000000001", []string{"TLandingsDeposit00000000000000001"},
		"TLandingsStranger00000000000000001", 145)
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, next_position, allowlist_revision)
		VALUES (?, ?, 'live:tron:canonical:v1', 41, 1)`, uuid.New(), n.network)
	token := uuid.New()
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_assets (
			id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id,
			state, reason_code)
		SELECT ?, blockchain_id, 'tron_trc20:TLandingsToken000000000000000001', 'tron_trc20', amount_model, decimals,
		       '{}', registered_revision, coin_id, 'pending_validation', 'test'
		  FROM chain_assets WHERE id = ?`, token, n.native)

	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		// Someone else's transaction, next after ours by hash: it lands nothing of ours.
		n.land(t, runtime, strings.Repeat("f", 64), 10)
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
		n.land(t, runtime, hash, 25)
		if got := n.waitsFor(t, 30); got != ReasonPayoutUnsettled {
			t.Fatalf("a payout landed again: reason %q, want %q", got, ReasonPayoutUnsettled)
		}
		testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				UPDATE withdrawals SET status = 'confirmed', completed_at = now(),
				       chain_transaction_id = (SELECT id FROM chain_transactions WHERE tx_hash = ?) WHERE id = ?`, hash, payout)
		})
		if got := n.waitsFor(t, 40); got != "" {
			t.Fatalf("a settled payout: reason %q, want none", got)
		}

		// Landed before its intent was written, as a recovery writes one: found by its hash.
		failed := uuid.New()
		failedHash := fmt.Sprintf("%064x", 0xfa11ed)
		failedLanding := n.land(t, runtime, failedHash, 30)
		testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id, amount, destination_type,
					destination_address, fee_policy, status, next_attempt_at, failure_code, failure_message, created_at,
					updated_at, completed_at, requested_by, external_id)
				SELECT ?, ?, ?, 1, 'address', 'TTotalsPayoutDestination0000000001', 'normal', 'failed', NULL,
				       'attempts_exhausted', 'it failed', month.ago, month.ago, month.ago, 'landings-test',
				       gen_random_uuid()::text
				  FROM (SELECT now() - interval '30 days' AS ago) AS month`,
				failed, n.network, n.native)
		})
		n.sign(t, n.db, failed, n.native, failedHash)
		if got := n.waitsFor(t, 30); got != ReasonPayoutLandedAfterFailure {
			t.Fatalf("a payout that landed a month after it failed: reason %q, want %q", got, ReasonPayoutLandedAfterFailure)
		}
		succeeded := func(succeeded any) {
			testutil.WithTriggersDisabled(t, n.db, "chain_transactions", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `UPDATE chain_transactions SET succeeded = ? WHERE id = ?`, succeeded, failedLanding)
			})
		}
		succeeded(false)
		if got := n.waitsFor(t, 30); got != "" {
			t.Fatalf("a payout the chain failed: reason %q, want none", got)
		}
		succeeded(nil)
		if got := n.waitsFor(t, 30); got != ReasonPayoutLandedAfterFailure {
			t.Fatalf("a landing whose outcome nobody recorded: reason %q, want %q", got, ReasonPayoutLandedAfterFailure)
		}
		succeeded(true)
		testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
			testutil.MustExec(t, tx, `UPDATE withdrawals SET failure_code = 'protocol_execution_failed' WHERE id = ?`,
				failed)
		})
		if got := n.waitsFor(t, 30); got != ReasonPayoutLandedAfterFailure {
			t.Fatalf("a payout the chain failed and paid after all: reason %q, want %q", got, ReasonPayoutLandedAfterFailure)
		}
		testutil.MustExec(t, n.db, `
			INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
			SELECT @network, @landing, wallet.id, @asset, -1, kind
			  FROM unnest(ARRAY['failed_payout_landed', 'outside_outflow']) AS kind,
			       (SELECT id FROM wallets WHERE address = @treasury) AS wallet`,
			map[string]any{"network": n.network, "landing": failedLanding, "asset": n.native, "treasury": n.mainWallet})
		acknowledge := func(kind string) {
			testutil.MustExec(t, n.db, `
				UPDATE treasury_incidents
				   SET acknowledged_at = now(), acknowledged_by = 'landings-test', acknowledgement_reason = 'settled'
				 WHERE chain_transaction_id = ? AND kind = ?`, failedLanding, kind)
		}
		acknowledge("outside_outflow")
		if got := n.waitsFor(t, 30); got != ReasonPayoutLandedAfterFailure {
			t.Fatalf("its incident not acknowledged: reason %q, want %q", got, ReasonPayoutLandedAfterFailure)
		}
		acknowledge("failed_payout_landed")
		if got := n.waitsFor(t, 30); got != "" {
			t.Fatalf("its incident acknowledged: reason %q, want none", got)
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

// A sweep or a gas top-up that landed waits for its 'sweep' role, open or failed however long ago.
func TestAReadingWaitsForEachLandedInternalMoveUntilItsRole(t *testing.T) {
	n := seedTotalsNetwork(t, "tron", "TLandingsTreasury000000000000000001", []string{"TLandingsDeposit00000000000000001"},
		"TLandingsStranger00000000000000001", 146)
	testutil.MustExec(t, n.db, `
		INSERT INTO chain_sync_checkpoints (id, blockchain_id, stream, next_position, allowlist_revision)
		VALUES (?, ?, 'live:tron:canonical:v1', 41, 1)`, uuid.New(), n.network)
	for _, move := range []struct{ kind, status string }{
		{"sweep", "broadcast"}, {"sweep", "failed"}, {"gas_top_up", "broadcast"}, {"gas_top_up", "failed"},
	} {
		t.Run(move.kind+" "+move.status, func(t *testing.T) {
			n.effectAt(t, 20, "canonical", "confirmed", n.mainWallet, "1")
			id, hash := uuid.New(), fmt.Sprintf("%064x", 0xbe1f0000+n.seq)
			testutil.WithTriggersDisabled(t, n.db, "withdrawals", func(tx *gorm.DB) {
				testutil.MustExec(t, tx, `
					INSERT INTO withdrawals (
						id, blockchain_id, chain_asset_id, kind, source_wallet_id, source_address, max_fee_atomic, amount,
						destination_type, destination_address, fee_policy, status, next_attempt_at, tx_hash, broadcast_at,
						failure_code, failure_message, created_at, updated_at, completed_at, requested_by)
					SELECT @id, @network, @asset, @kind, CASE WHEN sweeps THEN CAST(@deposit AS uuid) END,
					       CASE WHEN sweeps THEN @from END, CASE WHEN sweeps THEN 1000000 END, 1, 'address',
					       CASE WHEN sweeps THEN @treasury ELSE @from END, 'normal', @status, NULL, @hash, ago,
					       CASE WHEN failed THEN 'attempts_exhausted' END, CASE WHEN failed THEN 'it failed' END, ago, ago,
					       CASE WHEN failed THEN ago END, 'landings-test'
					  FROM (SELECT now() - interval '30 days' AS ago, @kind = 'sweep' AS sweeps, @status = 'failed' AS failed)
					       AS stamp`,
					map[string]any{"id": id, "network": n.network, "asset": n.native, "kind": move.kind, "status": move.status,
						"deposit": n.depositID, "from": n.ours[0], "treasury": n.mainWallet, "hash": hash})
			})
			if got := n.waitsFor(t, 40); got != "" {
				t.Fatalf("premise: a landing no move signed: reason %q, want none", got)
			}
			n.sign(t, n.db, id, n.native, hash)
			if got := n.waitsFor(t, 20); got != ReasonSweepUnlinked {
				t.Fatalf("landed with no role: reason %q, want %q", got, ReasonSweepUnlinked)
			}
			if got := n.waitsFor(t, 19); got != "" {
				t.Fatalf("landed above the reading: reason %q, want none", got)
			}
			testutil.MustExec(t, n.db, `
				INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
				SELECT id, blockchain_id, 'sweep' FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
				n.network, hash)
			if got := n.waitsFor(t, 40); got != "" {
				t.Fatalf("once its role named it: reason %q, want none", got)
			}
		})
	}
}
