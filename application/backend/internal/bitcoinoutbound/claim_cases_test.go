package bitcoinoutbound

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// count sent payouts like the fixture's, each with a signed intent and a resolved operator case. Written with the
// guards off.
func (f *outboundFixture) resolvedCases(t *testing.T, count int) {
	t.Helper()
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, amount, destination_type, destination_address, fee_policy, status,
				next_attempt_at, tx_hash, broadcast_at, attempt_count, requested_by, created_at, updated_at, external_id
			) SELECT md5('cased-w' || i)::uuid, blockchain_id, chain_asset_id, amount, 'address', destination_address,
			         'normal', 'broadcast', NULL, md5('cased-t' || i) || md5('cased-u' || i), now(), 1, 'bitcoin-cased',
			         now(), now(), gen_random_uuid()::text
			    FROM withdrawals, generate_series(1, ?) AS i WHERE id = ?`, count, f.withdrawalID)
	})
	testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO signed_transaction_intents (
				id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation, withdrawal_fencing_token, protocol,
				protocol_identity, tx_hash, signed_transaction_bytes, signed_transaction_sha256, signer_key_reference,
				signed_by, signed_at)
			SELECT md5('cased-i' || i)::uuid, md5('cased-w' || i)::uuid, blockchain_id, chain_asset_id, 1, 1, 'bitcoin',
			       '{}', md5('cased-t' || i) || md5('cased-u' || i), '\x01',
			       decode(md5('cased-t' || i) || md5('cased-u' || i), 'hex'), 'key', 'bitcoin-cased', now()
			  FROM withdrawals, generate_series(1, ?) AS i WHERE id = ?`, count, f.withdrawalID)
	})
	testutil.WithTriggersDisabled(t, f.db, "outbound_reconciliation_cases", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO outbound_reconciliation_cases (id, blockchain_id, withdrawal_id, signed_transaction_intent_id,
			       reason_code, status, next_attempt_at, resolution_code, resolution_actor_id, resolved_at, created_by)
			SELECT gen_random_uuid(), blockchain_id, withdrawal_id, id, 'bitcoin-cased', 'resolved', NULL,
			       'bitcoin-cased', 'bitcoin-cased', now(), 'bitcoin-cased'
			  FROM signed_transaction_intents WHERE signed_by = 'bitcoin-cased'`)
	})
}

// The blocks of the case table and its indexes the transaction has read.
func caseBlocks(t *testing.T, tx *gorm.DB) int64 {
	t.Helper()
	var blocks int64
	if err := tx.Raw(`
		SELECT COALESCE(sum(pg_stat_get_xact_blocks_fetched(relation)), 0)
		  FROM (SELECT 'outbound_reconciliation_cases'::regclass::oid AS relation
		         UNION ALL
		        SELECT indexrelid FROM pg_index WHERE indrelid = 'outbound_reconciliation_cases'::regclass) AS relations`).
		Row().Scan(&blocks); err != nil {
		t.Fatalf("count the transaction's case blocks: %v", err)
	}
	return blocks
}

// The claim asks each candidate's open case through its intents by key: on a live install's statistics a probe by the
// withdrawal, which no index leads with, read the whole case index for each candidate.
func TestTheBitcoinClaimAsksEachCandidatesCaseByKeyOnLiveStatistics(t *testing.T) {
	t.Parallel()
	const cases, small, large = 1000, 20, 2000
	f := newOutboundFixture(t)
	f.resolvedCases(t, cases)
	f.copies(t, small-1, "")
	networks := []uuid.UUID{f.blockchainID}
	blocks := func(queued int) int64 {
		testutil.LiveStatistics(t, f.db)
		var read int64
		// Rolled back, so each queue is claimed from scratch.
		_ = f.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			before := caseBlocks(t, tx)
			if _, err := store.Claim(context.Background(), "plan-probe", networks, time.Minute); err != nil {
				t.Fatalf("the claim behind %d payouts = %v, want one", queued, err)
			}
			read = caseBlocks(t, tx) - before
			return errors.New("rolled back")
		})
		t.Logf("the claim behind %d payouts over %d resolved cases read %d case blocks", queued, cases, read)
		return read
	}
	behindSmall := blocks(small)
	f.copies(t, large-small, "")
	if grown := blocks(large) - behindSmall; grown >= large-small {
		t.Fatalf("%d more payouts read %d more case blocks: the claim reads the case index whole for each candidate",
			large-small, grown)
	}
}
