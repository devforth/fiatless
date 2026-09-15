package evmsweep

import (
	"context"
	"math/big"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// TestTronTRC20ObservationPersistsTheStoredBlockSpelling drives
// ObserveTronTRC20Balances end to end on a Tron chain whose blocks are spelled
// the way the scanner stores them (bare lowercase hex). Until 2026-09-14
// nothing in the suite called this method at all: the TRC-20 lane -- USDT on
// Tron -- was covered only by the EVM and Solana token tests, which cannot
// spell a Tron hash, so the observation table's EVM-only block_hash CHECK and
// the 0x rendering in the shared persist path were both invisible.
func TestTronTRC20ObservationPersistsTheStoredBlockSpelling(t *testing.T) {
	treasury, deposit := newTronSweepKey(t), newTronSweepKey(t)
	core := seedConsolidationChain(t, consolidationSeed{
		coinCode: "trx", coinName: "Tronix", symbol: "TRX", chainCode: "tron", chainName: "Tron",
		network: string(models.TronTestnetNile), namespace: TronProfile.Namespace,
		reference: tronSweepFixtureReference, checkpointStream: TronProfile.CheckpointStream,
		nativeDecimals: 6, signerProfile: "tron-sweep", coinType: 195, addressType: "tron_base58check",
		treasuryAddress: treasury.Address(), depositAddress: deposit.Address(),
		owner: tronSweepFixtureOwner, seedCredit: "100",
		feeEventKind: "tron_transaction_fee", keyPrefix: "tron", txHashWidth: 8,
		feeEffectNamesWallet: true,
	})
	db, blockchainID := core.db, core.blockchainID
	const contract = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t" // USDT
	tokenKey := TronProfile.tokenAssetKey(contract)
	tokenAsset := provisioning.DeriveCanonicalAssetID(blockchainID, tokenKey)
	testutil.MustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals,
			identity, registered_revision, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'tron_trc20', 'atomic_integer', 6,
			jsonb_build_object('contract_address', ?::text), 1, now(), now())`,
		tokenAsset, blockchainID, core.coinID, tokenKey, contract)
	testutil.MustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled,
			sweep_enabled, allowlist_revision, verified_position, verified_block_hash,
			created_at, updated_at
		) VALUES (?, ?, 'active', true, true, true, 1, 1, ?, now(), now())`,
		tokenAsset, blockchainID, core.seed.blockHash(t, "ab"))
	core.requestAsset(t, tokenAsset)
	core.creditDeposit(t, tokenAsset, "25")

	policies, err := NewPolicySet([]AssetPolicy{
		{Namespace: TronProfile.Namespace, Reference: tronSweepFixtureReference,
			AssetKey: "native", MinimumSweepAmount: "0.000001", RetainAmount: "0"},
		{Namespace: TronProfile.Namespace, Reference: tronSweepFixtureReference,
			AssetKey: tokenKey, MinimumSweepAmount: "0.000001", RetainAmount: "0"},
	})
	if err != nil {
		t.Fatal(err)
	}
	store, err := NewStore(db, policies)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	session, err := store.QueueSession(ctx, QueueSessionRequest{
		ProjectID: core.projectID, BlockchainID: blockchainID, ChainAssetID: tokenAsset,
		RequestToken: uuid.New(), CreatedBy: tronSweepFixtureOwner,
	})
	if err != nil {
		t.Fatalf("QueueSession() for a TRC-20 asset: %v", err)
	}
	lease, err := store.ClaimPlanningForNetworks(ctx, "tron-planner", time.Minute, []uuid.UUID{blockchainID})
	if err != nil || lease == nil {
		t.Fatalf("ClaimPlanningForNetworks() lease=%v err=%v", lease, err)
	}
	if _, err := store.AdvancePlanningPage(ctx, *lease, 50); err != nil {
		t.Fatalf("AdvancePlanningPage(): %v", err)
	}
	var item struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := db.Raw(`SELECT id FROM evm_sweep_items WHERE session_id = ? AND status = 'queued'`,
		session.ID).Scan(&item).Error; err != nil || item.ID == uuid.Nil {
		t.Fatalf("planning enrolled no TRC-20 item: id=%s err=%v", item.ID, err)
	}

	network, err := NewTronObservationNetwork(
		blockchainID, tronSweepFixtureReference, "tron-sweep-grpc",
		stubTronNode{reference: tronSweepFixtureReference, balance: big.NewInt(25_000_000)},
	)
	if err != nil {
		t.Fatal(err)
	}
	observation, replayed, err := store.ObserveTronTRC20Balances(ctx, item.ID, network)
	if err != nil {
		t.Fatalf("ObserveTronTRC20Balances(): %v", err)
	}
	if replayed {
		t.Fatal("the first TRC-20 observation reported itself as a replay")
	}
	if want := core.seed.blockHash(t, "ab"); observation.BlockHash != want {
		t.Fatalf("stored block hash = %q, want the scanner's own spelling %q", observation.BlockHash, want)
	}
	if got := observation.ConfirmedEffectsTokenBalanceAtomic.Coefficient(); got.Cmp(big.NewInt(25_000_000)) != 0 {
		t.Fatalf("confirmed token balance = %s, want the credited 25000000", got)
	}
	if observation.EIP155ChainID != nil {
		t.Fatalf("a Tron TRC-20 observation carries an EIP-155 fence of %d", *observation.EIP155ChainID)
	}
	if _, replayed, err := store.ObserveTronTRC20Balances(ctx, item.ID, network); err != nil || !replayed {
		t.Fatalf("second observation replayed=%v err=%v, want a replay of the first", replayed, err)
	}
}
