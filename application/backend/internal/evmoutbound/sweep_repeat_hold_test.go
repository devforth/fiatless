package evmoutbound

import (
	"context"
	"math/big"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Owner 11-30: the repeat hold covers gas top-ups. A database restored to before a top-up landed queues it again; with
// a treasury incident naming its twin's transaction (the treasury's native to the deposit, exactly its amount) the
// treasury signs nothing until an operator releases it as paying something else.
func TestARestoredGasTopUpWhoseTwinLandedWaitsOnItsIncident(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 14)
	topUpID, _ := f.toppedUpSweep(t, source, "0.001", "100", roomyFee)
	f.landedTwin(t, source.lower(), "0.001", "1000000000000000")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000),
		deposits: map[common.Address]*big.Int{common.HexToAddress(source.address): new(big.Int)}}
	run := func() {
		asRuntime(t, f.preparationFixture, map[uuid.UUID]NodeRPC{f.blockchainID: node},
			func(worker *Worker) { cycle(t, worker, 1) })
	}
	run()
	if state := sweepState(t, f.db, topUpID); state != "queued/0/-/0/0/-" || len(node.sent) != 0 {
		t.Fatalf("the top-up whose twin landed is %s with %d sent, want queued and unsent", state, len(node.sent))
	}
	release := releaseDoor(t, f.db, topUpID, "that transfer paid another top-up")
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if _, err := ops.ReleaseRepeatedPayout(context.Background(), runtime, release); err != nil {
			t.Fatalf("release: %v", err)
		}
	})
	run()
	if state := sweepState(t, f.db, topUpID); !strings.HasPrefix(state, "broadcast/1/") || len(node.sent) != 1 {
		t.Fatalf("the released top-up is %s with %d sent, want it sent", state, len(node.sent))
	}
}

// A confirmed transaction the gateway did not sign: the treasury's native to destination, and the outside_outflow
// incident the treasury branch raises for it.
func (f *sweepFixture) landedTwin(t *testing.T, destination, amount, raw string) {
	t.Helper()
	var block struct {
		ID   uuid.UUID `gorm:"column:id"`
		Hash string    `gorm:"column:block_hash"`
	}
	if err := f.db.Raw(`SELECT id, block_hash FROM chain_blocks WHERE blockchain_id = ? AND position = 1`,
		f.blockchainID).Scan(&block).Error; err != nil || block.ID == uuid.Nil {
		t.Fatalf("read the fixture's first block: %v", err)
	}
	var policy uuid.UUID
	if err := f.db.Raw(`SELECT id FROM confirmation_policies WHERE blockchain_id = ? ORDER BY version LIMIT 1`,
		f.blockchainID).Row().Scan(&policy); err != nil || policy == uuid.Nil {
		t.Fatalf("read the fixture's confirmation policy: %v", err)
	}
	treasury := strings.ToLower(f.treasury)
	transfer, event, wallet, txHash := uuid.New(), uuid.New(), uuid.New(), "0x"+strings.Repeat("7", 64)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash, state, succeeded,
			sender_address, recipient_address, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			required_position, processed_position, confirmed_at, confirmation_calculated_at, scanner_stale,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'confirmed', true, ?, ?, ?, 1, 1, 1, 0, 100, 1, 1, now(), now(), false,
		          now(), now())`,
		transfer, f.blockchainID, txHash, block.ID, block.Hash, treasury, destination, policy)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
		                          event_key, tx_id, event_kind, source, status, finality, allowlist_revision)
		VALUES (?, ?, ?, 1, ?, ?, ?, ?, 'evm_native_transfer', 'node', 'canonical', 'confirmed', 1)`,
		event, f.blockchainID, block.ID, block.Hash, transfer, "evm:"+txHash+":native", txHash)
	for index, effect := range []struct{ address, amount, raw string }{
		{treasury, "-" + amount, "-" + raw}, {destination, amount, raw},
	} {
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
			                           amount, raw_amount, kind)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'balance_delta')`,
			uuid.New(), f.blockchainID, event, effect.address, index, f.nativeAssetID, effect.address, effect.amount,
			effect.raw)
	}
	testutil.MustExec(t, f.db, `INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		VALUES (?, ?, ?, 0, 'm/44''/60''/0''/0/0')`, wallet, f.treasury, f.metaID)
	testutil.MustExec(t, f.db, `
		INSERT INTO treasury_incidents (blockchain_id, chain_transaction_id, wallet_id, chain_asset_id, amount, kind)
		VALUES (?, ?, ?, ?, ?::numeric, 'outside_outflow')`, f.blockchainID, transfer, wallet, f.nativeAssetID,
		"-"+amount)
}
