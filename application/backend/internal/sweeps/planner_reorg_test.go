package sweeps

import (
	"context"
	"crypto/sha256"
	"math/big"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// A settled Tron sweep a reorg took off the chain keeps its address in flight while its bytes can still land, and once
// they landed again until they confirm. Once they expired the address is planned again. The sweep and its rows are written as their lanes would, their guards off.
func TestASweepAReorgTookHoldsItsAddressUntilItExpires(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	f := newPlannerFixture(t, tronPlannerSeed())
	f.sweepOnly(t, f.native)
	wallet, address := f.wallet(t)
	f.credit(t, wallet, f.native, "25")
	node := newPlannerTronNode()
	node.trx[address] = big.NewInt(25_000_000)
	digest := sha256.Sum256([]byte{1})
	names := map[string]any{"sweep": f.move(t, f.db, "sweep", f.native, wallet, nil), "network": f.network,
		"asset": f.native, "hash": f.hash(t, chainhash.Transaction, "e1"), "transaction": uuid.New(),
		"policy": f.policyID, "digest": digest[:], "tip": uuid.New(), "tip_hash": f.hash(t, chainhash.Block, "e2"),
		"parent": f.hash(t, chainhash.Block, "e3")}
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, state, effective_policy_id, effective_policy_version,
		       required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
		       reverted_at, confirmation_calculated_at, scanner_stale, created_at, updated_at)
		VALUES (@transaction, @network, @hash, 'reverted', @policy, 1, 1, 0, 1, 0, now(), now(), false, now(), now())`, names)
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals
			   SET status = 'confirmed', tx_hash = @hash, broadcast_at = clock_timestamp(), next_attempt_at = NULL,
			       chain_transaction_id = @transaction, completed_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = @sweep`, names)
	})
	testutil.WithTriggersDisabled(t, f.db, "signed_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			INSERT INTO signed_transaction_intents (id, withdrawal_id, blockchain_id, chain_asset_id, signing_generation,
			       withdrawal_fencing_token, protocol, protocol_identity, tx_hash, signed_transaction_bytes,
			       signed_transaction_sha256, signer_key_reference, signed_by, signed_at, tron_expiration)
			SELECT gen_random_uuid(), @sweep, @network, @asset, 1, 1, 'tron', '{}'::jsonb, @hash, '\x01'::bytea, @digest,
			       'deposit-key', 'planner-test', clock_timestamp(), block_time - interval '1 second'
			  FROM chain_blocks WHERE blockchain_id = @network AND position = 1`, names)
	})
	planner := f.planner(t, f.tronFamily(node))
	outcome, err := planner.RunNow(ctx, f.network)
	if err != nil || len(outcome.Queued) != 0 || outcome.Reasons[ReasonInFlight] != 1 {
		t.Fatalf("an address whose sweep can still land: %+v (%v)", outcome, err)
	}
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions AS landing
		   SET state = 'detected', reverted_at = NULL, inclusion_block_id = block.id, inclusion_position = block.position,
		       inclusion_block_hash = block.block_hash
		  FROM chain_blocks AS block
		 WHERE landing.id = @transaction AND block.blockchain_id = @network AND block.position = 1`, names)
	outcome, err = planner.RunNow(ctx, f.network)
	if err != nil || len(outcome.Queued) != 0 || outcome.Reasons[ReasonInFlight] != 1 {
		t.Fatalf("an address whose sweep landed again and is not confirmed: %+v (%v)", outcome, err)
	}
	testutil.MustExec(t, f.db, `
		UPDATE chain_transactions
		   SET state = 'reverted', reverted_at = now(), inclusion_block_id = NULL, inclusion_position = NULL,
		       inclusion_block_hash = NULL
		 WHERE id = @transaction`, names)

	// The block past the expiration is buried deeper than any reorg goes.
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (@tip, @network, 65, @tip_hash, @parent, now(), 'canonical')`, names)
	testutil.MustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET next_position = 66, last_block_id = @tip, last_block_hash = @tip_hash, observed_position = 65,
		       observed_hash = @tip_hash, updated_at = clock_timestamp()
		 WHERE blockchain_id = @network`, names)
	if outcome, err = planner.RunNow(ctx, f.network); err != nil || len(outcome.Queued) != 1 {
		t.Fatalf("an address whose sweep expired: %+v (%v)", outcome, err)
	}
}
