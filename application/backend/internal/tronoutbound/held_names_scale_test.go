package tronoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// An outflow of amount of the asset to the payouts' destination with an incident naming it.
func (f adoptionFixture) outflowIncident(t *testing.T, assetID uuid.UUID, amount string) {
	t.Helper()
	wallet, transfer, event := f.seedTreasuryWallet(t), uuid.New(), uuid.New()
	destination := f.text(t, `SELECT destination_address FROM withdrawals WHERE id = ?`, f.withdrawalID)
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			sender_address, recipient_address, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			required_position, confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		) SELECT ?, block.blockchain_id, 'held-names-outflow', block.id, 1, block.block_hash, 'confirmed', true, ?, ?,
		         policy.id, policy.version, 'count', policy.required_confirmation_count,
		         policy.required_confirmation_count, 0, 100, policy.required_confirmation_count, now(), now(), false,
		         now(), now()
		    FROM chain_blocks AS block
		    JOIN confirmation_policy_heads AS head ON head.blockchain_id = block.blockchain_id
		    JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		   WHERE block.blockchain_id = ? AND block.position = 1`,
		transfer, f.signer.Address(), destination, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
		                          event_key, tx_id, event_kind, source, status, finality, allowlist_revision)
		SELECT ?, blockchain_id, inclusion_block_id, 1, inclusion_block_hash, id, 'tron:held-names:transfer',
		       'held-names-outflow', 'tron_trc20_transfer', 'node', 'canonical', 'finalized', 1
		  FROM chain_transactions WHERE id = ?`, event, transfer)
	for index, effect := range []struct{ address, amount string }{
		{f.signer.Address(), "-" + amount}, {destination, amount},
	} {
		mustExec(t, f.db, `
			INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
			                           amount, raw_amount, kind)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, trim_scale(?::numeric * 1000000)::text, 'balance_delta')`,
			uuid.New(), f.blockchainID, event, effect.address, index, assetID, effect.address, effect.amount,
			effect.amount)
	}
	mustExec(t, f.db, `
		INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
		VALUES (?, ?, ?, ?, -?::numeric, 'outside_outflow')`, f.blockchainID, transfer, wallet, assetID, amount)
}

// R30-SCALE-HELD-NAMES: 200,000 queued payouts of a token held over its fee limit, an incident on that token present:
// an idle claim names what holds them back within its bound on statistics from before the payouts, none and fresh. The
// scanner gate is asked once per network and revision, the repeat hold's incidents once per statement.
func TestHeldPayoutsAreNamedAtScale(t *testing.T) {
	testutil.Budget(t)
	const rows, bound = 200_000, 400 * time.Millisecond
	f := newAdoptionFixture(t)
	prices := pricedAt(210)
	token, node := f.usdtPayout(t, &prices)
	f.runShipped(t, node, 1)
	if got := f.tokenHold(t, token.assetID); got != token.withdrawalID.String()+"/true" {
		t.Fatalf("premise: the token's hold is %s", got)
	}
	f.outflowIncident(t, token.assetID, "9.9")
	// Statistics from before the payouts, kept there: autovacuum is off for the tables the statement reads.
	mustExec(t, f.db, `ANALYZE withdrawals`)
	mustExec(t, f.db, `ANALYZE outbound_fee_limit_holds`)
	for _, table := range []string{"withdrawals", "outbound_fee_limit_holds", "chain_sync_checkpoints"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision, amount, raw_amount, destination_type,
			destination_address, fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
		) SELECT gen_random_uuid(), blockchain_id, chain_asset_id, 1, 7.5, '7.5', 'address',
		         destination_address, 'normal', 'queued', now(), 'tron-treasury-test', clock_timestamp(),
		         clock_timestamp(), gen_random_uuid()::text
		    FROM withdrawals, generate_series(1, ?) WHERE id = ?`, rows, token.withdrawalID)
	f.park(t, token.withdrawalID)
	logs := captureLogs(t)
	for _, statistics := range []string{"before the payouts", "none", "fresh"} {
		switch statistics {
		case "none":
			mustExec(t, f.db, `SELECT pg_clear_relation_stats('public', 'withdrawals')`)
			mustExec(t, f.db, `SELECT pg_clear_relation_stats('public', 'outbound_fee_limit_holds')`)
		case "fresh":
			mustExec(t, f.db, `VACUUM ANALYZE withdrawals`)
			mustExec(t, f.db, `ANALYZE outbound_fee_limit_holds`)
		}
		logs.Reset()
		began := time.Now()
		_, err := f.store.Claim(context.Background(), "scale-probe", f.networks(), time.Minute)
		took := time.Since(began)
		t.Logf("statistics %s: an idle claim over %d queued payouts took %s", statistics, rows, took.Round(time.Millisecond))
		if !errors.Is(err, ErrNoWork) || logs.Len() != 0 {
			t.Fatalf("statistics %s: the idle claim = %v and logged %q, want no work and nothing held but by the fee "+
				"limit", statistics, err, logs.String())
		}
		if took > bound {
			t.Errorf("statistics %s: an idle claim took %s, past its %s", statistics, took.Round(time.Millisecond), bound)
		}
	}
}
