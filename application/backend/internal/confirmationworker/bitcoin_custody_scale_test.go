package confirmationworker

import (
	"context"
	"testing"

	"fiatless/internal/treasurycustody"

	"gorm.io/gorm"
)

// A dust transaction and its canonical event per i in 1..count, in the block of the transaction at 900, on statistics
// from before them.
func (f *treasuryFixture) dustTransactions(t *testing.T, count int) {
	t.Helper()
	mustExec(t, f.db, `ANALYZE`)
	for _, table := range []string{"chain_transactions", "chain_events", "chain_effects", "project_asset_postings"} {
		mustExec(t, f.db, `ALTER TABLE `+table+` SET (autovacuum_enabled = false)`)
	}
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count,
			progress_percent, confirmed_at, confirmation_calculated_at, scanner_stale, scanner_lag, created_at, updated_at)
		SELECT md5('dust' || i)::uuid, model.blockchain_id, lpad(to_hex(i), 64, '0'), model.inclusion_block_id,
		       model.inclusion_position, model.inclusion_block_hash, 'confirmed', true, model.effective_policy_id,
		       model.effective_policy_version, 'count', model.required_confirmation_count,
		       model.required_confirmation_count, 0, 100, now(), now(), false, 0, now(), now()
		  FROM (SELECT * FROM chain_transactions WHERE blockchain_id = ? AND inclusion_position = 900) AS model,
		       generate_series(1, ?) AS i`, f.blockchainID, count)
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time)
		SELECT md5('dust-event' || i)::uuid, model.blockchain_id, model.inclusion_block_id, model.inclusion_position,
		       model.inclusion_block_hash, md5('dust' || i)::uuid, 'dust:' || lpad(to_hex(i), 64, '0'),
		       lpad(to_hex(i), 64, '0'), 'treasury_fixture_transfer', 'node', 'canonical', 'confirmed', 1, now()
		  FROM (SELECT * FROM chain_transactions WHERE blockchain_id = ? AND inclusion_position = 900
		          AND tx_hash NOT LIKE '0000000000%') AS model,
		       generate_series(1, ?) AS i`, f.blockchainID, count)
	// The worker dropped them: confirmed, nothing late.
	mustExec(t, f.db, `DELETE FROM late_work_transactions WHERE blockchain_id = ?`, f.blockchainID)
}

// Attacker-sized: 4,000 dust outputs to a Bitcoin treasury, confirmed and posted, on statistics from before them. The
// custody task reads each one's event once, by key: the reading's search for a waiting movement joined every treasury
// effect to the network's every event, 2.4 minutes here and growing with the square of the dust.
func TestABitcoinCustodyTaskReadsEachTreasuryEffectsEventOnce(t *testing.T) {
	t.Parallel()
	const dust = 4_000
	f := seedTreasuryNetwork(t, segwitTreasury)
	f.record(t, treasuryTransaction{position: 900, effects: []treasuryEffect{{address: f.network.treasury, amount: "1"}}})
	f.block(t, 989)
	f.completeHistory(t, 1, f.assetID)
	f.requireConfirmations(t, 1)
	f.evaluate(t)
	f.dustTransactions(t, dust)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
		SELECT gen_random_uuid(), ?, md5('dust-event' || i)::uuid, 'dust:0', 0, ?, ?, 0.0000033, '0.0000033',
		       'balance_delta'
		  FROM generate_series(1, ?) AS i`, f.blockchainID, f.assetID, f.network.treasury, dust)
	// Posted, as the branch posts a stranger's credit to the treasury.
	mustExec(t, f.db, `
		INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id) VALUES (gen_random_uuid(), ?, ?)
		ON CONFLICT DO NOTHING`, f.blockchainID, f.assetID)
	mustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
			source_type, chain_effect_id, created_by, effective_at)
		SELECT gen_random_uuid(), account.id, effect.blockchain_id, effect.chain_asset_id, 'credit', effect.amount,
		       effect.raw_amount, 'chain_effect', 'chain_effect', effect.id, 'bitcoin-custody-scale-test', now()
		  FROM chain_effects AS effect
		  JOIN project_asset_accounts AS account ON account.chain_asset_id = effect.chain_asset_id
		 WHERE effect.blockchain_id = ? AND effect.effect_key = 'dust:0'`, f.blockchainID)
	// A reading is taken at most every half minute.
	mustExec(t, f.db, `UPDATE treasury_custody SET read_at = read_at - interval '1 minute' WHERE blockchain_id = ?`,
		f.blockchainID)

	ctx, cancel := context.WithTimeout(t.Context(), CustodyEvaluationInterval)
	defer cancel()
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		_, before := effectAndEventReads(t, tx)
		if err := treasurycustody.EvaluateDue(ctx, tx, f.blockchainID, PostingPaths(), f.processor.reorgDepth); err != nil {
			return err
		}
		// The reading's sum and the evaluation's count each read every effect's event once.
		_, events := effectAndEventReads(t, tx)
		t.Logf("the custody task read %d events for %d treasury effects", events-before, dust+1)
		if events-before > 3*dust {
			t.Errorf("the custody task read %d events for %d treasury effects", events-before, dust+1)
		}
		return nil
	}); err != nil {
		t.Fatalf("the custody task: %v", err)
	}
	if position, balance, _ := f.custodyRow(t, f.assetID); position != treasuryProcessedPosition || balance != "1.0132" {
		t.Fatalf("custody = %s at %d, want 1.0132 at %d", balance, position, treasuryProcessedPosition)
	}
	if got := f.evaluation(t, f.assetID); !got.Evaluated {
		t.Fatalf("evaluation = %+v, want the new reading evaluated", got)
	}
}

// 4,000 events on a network, on statistics from before them: each new effect's foreign key looks its event up by
// (id, network), and migration 126's position index is partial so that lookup never takes it. Whole, it took it on young
// statistics and read the network's every event per effect: an ingestion quadratic in the network's history.
func TestAnEffectsForeignKeyReadsItsEventByKey(t *testing.T) {
	t.Parallel()
	const events, effects = 4_000, 1_000
	f := seedTreasuryNetwork(t, segwitTreasury)
	f.record(t, treasuryTransaction{position: 900, effects: []treasuryEffect{{address: f.network.treasury, amount: "1"}}})
	f.dustTransactions(t, events)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		_, before := effectAndEventReads(t, tx)
		mustExec(t, tx, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
			SELECT gen_random_uuid(), ?, md5('dust-event' || i)::uuid, 'dust:0', 0, ?, ?, 0.0000033, '0.0000033',
			       'balance_delta'
			  FROM generate_series(1, ?) AS i`, f.blockchainID, f.assetID, f.network.treasury, effects)
		_, after := effectAndEventReads(t, tx)
		t.Logf("%d effects' foreign keys read %d of the network's %d events", effects, after-before, events+1)
		// The foreign key and the custody totals' and wallet movements' triggers (migrations 138 and 143) once each.
		if after-before > 3*effects {
			t.Errorf("%d effects' foreign keys read %d of the network's %d events, want one per reader", effects,
				after-before, events+1)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}
