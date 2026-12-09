package sweeps

import (
	"context"
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/pkg/chainhash"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// An open reorg case on a sweep from the address keeps the address in flight: the planner plans it again only once the
// case is resolved. The sweep, its intent and the case are written as their lanes would, their guards off.
func TestAnOpenReorgCaseHoldsItsAddress(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, solanaPlannerSeed())
	wallet, address := f.wallet(t, f.native)
	f.credit(t, wallet, f.native, "25")
	node := &plannerSolanaNode{fakeSolanaNode: fakeSolanaNode{reference: f.seed.reference},
		lamports: map[string]*big.Int{address: new(big.Int).Mul(big.NewInt(25), big.NewInt(1e9))},
		tokens:   map[string]*big.Int{}}
	sweep, intent, reorg := f.move(t, f.db, "sweep", f.native, wallet, nil), uuid.New(), uuid.New()
	hash := f.hash(t, chainhash.Transaction, "e1")
	digest := sha256.Sum256([]byte{1})
	names := map[string]any{"sweep": sweep, "network": f.network, "asset": f.native, "hash": hash, "intent": intent,
		"case": reorg, "block": f.blockID, "block_hash": f.blockHash, "digest": digest[:]}
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals
			   SET status = 'confirmed', tx_hash = @hash, broadcast_at = clock_timestamp(), next_attempt_at = NULL,
			       chain_transaction_id = (SELECT id FROM chain_transactions WHERE blockchain_id = @network LIMIT 1),
			       completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = @sweep`, names)
	})
	testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation,
			       withdrawal_fencing_token, protocol, protocol_identity, tx_hash, signed_transaction_bytes,
			       signed_transaction_sha256, signer_key_reference, signed_by, signed_at,
			       solana_last_valid_block_height, solana_signed_at_block_height, solana_rent_lamports)
			VALUES (@intent, @sweep, @network, @asset, 1, 1, 'solana', '{}'::jsonb, @hash, '\x01'::bytea, @digest,
			        'deposit-key', 'planner-test', clock_timestamp(), 2, 1, 0)`, names)
	})
	testutil.WithTriggersDisabled(t, f.db, "outbound_canonical_reorg_cases", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO outbound_canonical_reorg_cases (id, withdrawal_id, blockchain_id, chain_asset_id,
			       chain_transaction_id, signed_transaction_intent_id, generation, status, tx_hash,
			       former_withdrawal_status, former_transaction_state, former_inclusion_block_id,
			       former_inclusion_position, former_inclusion_block_hash)
			SELECT @case, @sweep, @network, @asset, withdrawal.chain_transaction_id, @intent, 1, 'open', @hash,
			       'confirmed', 'confirmed', @block, 1, @block_hash
			  FROM withdrawals AS withdrawal WHERE withdrawal.id = @sweep`, names)
	})
	planner := f.planner(t, f.solanaFamily(node))
	outcome, err := planner.RunNow(ctx, f.network)
	if err != nil || len(outcome.Queued) != 0 || outcome.Reasons[ReasonInFlight] != 1 {
		t.Fatalf("an address with an open reorg case: %+v (%v)", outcome, err)
	}
	testutil.WithTriggersDisabled(t, f.db, "outbound_canonical_reorg_cases", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE outbound_canonical_reorg_cases
			   SET status = 'resolved', reappeared_at = clock_timestamp(), resolved_at = clock_timestamp(),
			       updated_at = clock_timestamp()
			 WHERE id = @case`, names)
	})
	if outcome, err = planner.RunNow(ctx, f.network); err != nil || len(outcome.Queued) != 1 {
		t.Fatalf("the case resolved: %+v (%v)", outcome, err)
	}
}
