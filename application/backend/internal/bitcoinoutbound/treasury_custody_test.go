package bitcoinoutbound

import (
	"context"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A consolidation that landed at block 6 with the treasury's credit, and nothing linked yet.
func (f *outboundFixture) landedConsolidation(t *testing.T) *Worker {
	t.Helper()
	f.fundDeposit(t, 21, strings.Repeat("a1", 32), 0, 400_000)
	settings := f.sweepSettings()
	worker := f.sweepWorker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), f.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("run the sweep: %v", err)
	}
	txid := f.scalar(t, `SELECT txid FROM bitcoin_sweep_intents WHERE blockchain_id = ?`, f.blockchainID)
	credit := f.scalar(t, `
		SELECT trim_scale(treasury_sat::numeric / 100000000)::text FROM bitcoin_sweep_intents WHERE txid = ?`, txid)
	blockID, blockHash, transactionID, eventID := uuid.New(), strings.Repeat("66", 32), uuid.New(), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, 6, ?, ?, now(), 'canonical')`,
		blockID, f.blockchainID, blockHash, strings.Repeat("22", 32))
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale
		) SELECT ?, ?, ?, ?, 6, ?, 'confirmed', policy_id, 1, 1, 1, 0, 100, now(), now(), false
		    FROM confirmation_policy_heads WHERE blockchain_id = ?`,
		transactionID, f.blockchainID, txid, blockID, blockHash, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
			event_kind, source, status, finality, allowlist_revision, event_time
		) VALUES (?, ?, ?, 6, ?, ?, ?, ?, 'bitcoin_transfer', 'node', 'canonical', 'confirmed', 1, now())`,
		eventID, f.blockchainID, blockID, blockHash, transactionID, "sweep:"+txid, txid)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, ?::numeric, (?::numeric * 100000000)::bigint::text, 'balance_delta')`,
		uuid.New(), f.blockchainID, eventID, "out:"+txid+":0", f.assetID, f.treasury, credit, credit)
	mustExec(t, f.db, `UPDATE chain_sync_checkpoints SET next_position = 100 WHERE blockchain_id = ?`, f.blockchainID)
	return worker
}

func (f *outboundFixture) custodyReason(t *testing.T) string {
	t.Helper()
	var evaluation treasurycustody.Evaluation
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		var err error
		evaluation, err = treasurycustody.Evaluate(
			tx, confirmationworker.PostingPaths(), f.blockchainID, f.assetID, 10, "")
		return err
	}); err != nil {
		t.Fatalf("evaluate: %v", err)
	}
	return evaluation.Reason
}

// A landed consolidation posts once its lane links it, also when its run gave up; until then a Count waits.
func TestALandedConsolidationBlocksTheCountAndNamesItself(t *testing.T) {
	t.Parallel()
	t.Run("unlinked, then linked and unposted", func(t *testing.T) {
		fixture := newOutboundFixture(t)
		worker := fixture.landedConsolidation(t)
		if got := fixture.custodyReason(t); got != treasurycustody.ReasonSweepUnlinked {
			t.Fatalf("reason = %q with the consolidation unlinked, want %q", got, treasurycustody.ReasonSweepUnlinked)
		}
		if err := worker.LinkSweeps(context.Background(), fixture.sweepSettings()); err != nil {
			t.Fatalf("link the sweep: %v", err)
		}
		if got := fixture.custodyReason(t); got != treasurycustody.ReasonMovementUnposted {
			t.Fatalf("reason = %q with the credit linked and unposted, want %q", got, treasurycustody.ReasonMovementUnposted)
		}
	})
	t.Run("its run gave up", func(t *testing.T) {
		fixture := newOutboundFixture(t)
		worker := fixture.landedConsolidation(t)
		mustExec(t, fixture.db, `
			UPDATE bitcoin_sweep_runs
			   SET status = 'failed', failure_code = 'lane_gave_up', updated_at = clock_timestamp()
			 WHERE blockchain_id = ?`, fixture.blockchainID)
		if got := fixture.custodyReason(t); got != treasurycustody.ReasonSweepUnlinked {
			t.Fatalf("reason = %q with the run failed and its transaction landed, want %q: the lane still links it",
				got, treasurycustody.ReasonSweepUnlinked)
		}
		fixture.consumeSweepReservation(t,
			fixture.scalar(t, `SELECT txid FROM bitcoin_sweep_intents WHERE blockchain_id = ?`, fixture.blockchainID))
		if err := worker.LinkSweeps(context.Background(), fixture.sweepSettings()); err != nil {
			t.Fatalf("link the sweep: %v", err)
		}
		if got := fixture.custodyReason(t); got != treasurycustody.ReasonMovementUnposted {
			t.Fatalf("reason = %q with the credit linked and unposted, want %q", got, treasurycustody.ReasonMovementUnposted)
		}
	})
}
