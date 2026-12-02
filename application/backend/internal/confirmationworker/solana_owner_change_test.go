package confirmationworker

import (
	"fmt"
	"strings"
	"testing"
	"time"

	assetidentity "fiatless/internal/assets"
	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/chainsync/scan"
	chainsolana "fiatless/internal/chainsync/solana"
	"fiatless/internal/testutil"
	"fiatless/pkg/chainhash"

	solanago "github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type solanaCustomers struct {
	db                             *gorm.DB
	blockchainID, native, token    uuid.UUID
	mint, treasury, customer       string
	stranger, strangerA, strangerB string
}

func solanaKeyOf(fill byte) string {
	var raw [32]byte
	for i := range raw {
		raw[i] = fill
	}
	return solanago.PublicKeyFromBytes(raw[:]).String()
}

// A devnet network with one customer asking for SOL and one allowlisted SPL mint.
func seedSolanaCustomers(t *testing.T) solanaCustomers {
	t.Helper()
	f := solanaCustomers{
		db: testutil.NewPostgresDB(t), blockchainID: uuid.New(),
		mint: solanaKeyOf(0x31), treasury: solanaKeyOf(0x70), customer: solanaKeyOf(0xa1),
		stranger: solanaKeyOf(0x5e), strangerA: solanaKeyOf(0x5a), strangerB: solanaKeyOf(0x5b),
	}
	db, chainID, coinID := f.db, uuid.New(), uuid.New()
	suffix := f.blockchainID.String()[:8]
	identity, err := assetidentity.NewSolanaFungible(string(assetidentity.SolanaOriginalTokenProgram), f.mint)
	if err != nil {
		t.Fatal(err)
	}
	f.native = provisioning.DeriveCanonicalAssetID(f.blockchainID, "native")
	f.token = provisioning.DeriveCanonicalAssetID(f.blockchainID, identity.Key().String())
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Solana', 'SOL')`,
		coinID, "sol-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Solana', 'SOL', ?, true)`, chainID, "sol-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Owner change test', 'SOL', 'devnet')`, f.blockchainID, chainID)
	// The revision must list the mint, or the writer refuses every token effect.
	mustExec(t, db, `
		INSERT INTO asset_allowlist_revisions (
			blockchain_id, revision, manifest, asset_count, content_hash, created_by, activated_at
		) VALUES (?, 1, jsonb_build_array(jsonb_build_object('asset_id', ?::text),
		          jsonb_build_object('asset_id', ?::text)), 2, ?, 'owner-change-test', now())`,
		f.blockchainID, f.native, f.token, "sha256:owner-change-"+suffix)
	if err := provisioning.Seed(t.Context(), db, []provisioning.Network{{
		BlockchainID: f.blockchainID, Namespace: "solana", Reference: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
		NativeDecimals: 9, RequiredConfirmations: 1,
		ProvisioningReason: "owner change test", VerificationSource: "test",
	}}, "owner-change-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO chain_assets (
			id, blockchain_id, coin_id, asset_key, standard, amount_model, decimals, identity, registered_revision
		) VALUES (?, ?, ?, ?, 'solana_spl', 'atomic_integer', 6, ?::jsonb, 1)`,
		f.token, f.blockchainID, coinID, identity.Key().String(), string(identity.IdentityJSON()))
	mustExec(t, db, `
		INSERT INTO chain_asset_states (
			chain_asset_id, blockchain_id, state, deposit_enabled, withdraw_enabled, allowlist_revision,
			verified_position, verification
		) VALUES (?, ?, 'active', true, true, 1, 0, '{"source": "test"}')`, f.token, f.blockchainID)

	metaID := uuid.New()
	mustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
		metaID, f.treasury, f.blockchainID)
	for index, address := range []string{f.treasury, f.customer} {
		walletID := uuid.New()
		mustExec(t, db, `
			INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`,
			walletID, address, metaID, index, fmt.Sprintf("m/44'/501'/%d'/0'", index))
		if address == f.treasury {
			continue
		}
		depositID := uuid.New()
		mustExec(t, db, `
			INSERT INTO deposit_wallets (
				id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type,
				address, status, next_attempt_at, completed_at, requested_by
			) VALUES (?, ?, ?, 'customer-a', 'solana_base58', 'solana_base58', ?, 'active', NULL, now(), 'owner-change-test')`,
			depositID, f.blockchainID, walletID, address)
		for _, asset := range []uuid.UUID{f.native, f.token} {
			mustExec(t, db, `
				INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, allowlist_revision)
				VALUES (?, ?, ?, 1)`, depositID, f.blockchainID, asset)
		}
	}
	return f
}

// Decoded by the real decoder at a new canonical block.
func (f solanaCustomers) transaction(
	t *testing.T, position uint64, signature byte, keys []string, pre, post []chainsolana.TokenBalance,
) canonical.Transaction {
	t.Helper()
	// As the scanner stores a block hash: base58.
	spelled := func(position uint64) string {
		hash, err := chainhash.Block(chainhash.Solana, fmt.Sprintf("%064x", position))
		if err != nil {
			t.Fatal(err)
		}
		return hash
	}
	blockHash := spelled(position)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status, finality)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'provisional')`,
		blockID, f.blockchainID, position, blockHash, spelled(position-1))
	decoder, err := chainsolana.NewDecoder(chainsolana.Asset{ChainAssetID: f.native, Decimals: 9},
		map[string]chainsolana.Asset{f.mint: {ChainAssetID: f.token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(chainsolana.Observation{
		Signature: "0x" + strings.Repeat(fmt.Sprintf("%02x", signature), 64), BlockHash: blockHash, Slot: position,
		AccountKeys:  keys,
		PreBalances:  []uint64{1_000_000_000, 2_039_280, 2_039_280, 1},
		PostBalances: []uint64{999_995_000, 2_039_280, 2_039_280, 1},
		FeeLamports:  5000, Succeeded: true,
		PreTokenBalances: pre, PostTokenBalances: post,
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime, blockHash)
	if err != nil {
		t.Fatal(err)
	}
	return transaction
}

// The project's token ledger and the customer's confirmed token balance (what the sweep reads).
func (f solanaCustomers) tokenBalances(t *testing.T) (string, string) {
	t.Helper()
	var ledger, wallet string
	if err := f.db.Raw(`
		SELECT COALESCE(trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)), 0)::text
		  FROM project_asset_postings WHERE chain_asset_id = ?`, f.token).Scan(&ledger).Error; err != nil {
		t.Fatal(err)
	}
	if err := f.db.Raw(`
		SELECT COALESCE((SELECT trim_scale(confirmed_amount) FROM wallet_asset_balances
		                  WHERE address = ? AND chain_asset_id = ?), 0)::text`,
		f.customer, f.token).Scan(&wallet).Error; err != nil {
		t.Fatal(err)
	}
	return ledger, wallet
}

// A stranger empties its own token account and hands it to a customer with SetAuthority. Nothing of ours moved,
// so the ledger stays at 0, and the customer's next real deposit is credited in full.
func TestAStrangersOwnerChangeDebitsNoDepositWallet(t *testing.T) {
	t.Parallel()
	f := seedSolanaCustomers(t)
	stranger, customer := f.stranger, f.customer
	program := string(assetidentity.SolanaOriginalTokenProgram)
	handover := f.transaction(t, 100, 0xe7, []string{f.stranger, f.strangerA, f.strangerB, program},
		[]chainsolana.TokenBalance{
			{AccountIndex: 1, Mint: f.mint, Owner: &stranger, RawAmount: "100000000", Decimals: 6},
			{AccountIndex: 2, Mint: f.mint, Owner: &stranger, RawAmount: "0", Decimals: 6},
		},
		[]chainsolana.TokenBalance{
			{AccountIndex: 1, Mint: f.mint, Owner: &customer, RawAmount: "0", Decimals: 6},
			{AccountIndex: 2, Mint: f.mint, Owner: &stranger, RawAmount: "100000000", Decimals: 6},
		})
	for _, event := range handover.Events {
		for _, effect := range event.Effects {
			if effect.Address == f.customer {
				t.Fatalf("the hand-over names the customer: %s %s %s", event.EventKey, effect.EffectKey,
					effect.Amount.String())
			}
		}
	}
	// Stored and confirmed anyway, as if the scanner kept it: nothing may post.
	transactionID := writeAsScanner(t, f.db, f.blockchainID, handover)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		mustExec(t, runtime, `
			INSERT INTO chain_sync_checkpoints (
				id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
				version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
				scanner_stale, scanner_lag
			) VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?, ?, now(), now(), false, 0)`,
			uuid.New(), f.blockchainID, chainsolana.Stream, handover.Block.Position+1, handover.Block.ID,
			handover.Block.Hash, handover.Block.Position, handover.Block.Hash)
		processor, err := NewProcessor(runtime, "owner-change-test")
		if err != nil {
			t.Fatal(err)
		}
		if err := processor.ProcessNext(t.Context(), f.blockchainID, chainsolana.Stream); err != nil {
			t.Fatalf("confirm the hand-over: %v", err)
		}
	})
	var state string
	if err := f.db.Raw(`SELECT state FROM chain_transactions WHERE id = ?`, transactionID).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	if state != "confirmed" {
		t.Fatalf("premise: the hand-over is %s, not confirmed", state)
	}
	if ledger, wallet := f.tokenBalances(t); ledger != "0" || wallet != "0" {
		t.Fatalf("a stranger's hand-over moved our ledger to %s and the customer's balance to %s, want 0 and 0",
			ledger, wallet)
	}

	customerATA := solanaKeyOf(0xa7)
	deposit := f.transaction(t, 101, 0xe8, []string{f.stranger, f.strangerB, customerATA, program},
		[]chainsolana.TokenBalance{
			{AccountIndex: 1, Mint: f.mint, Owner: &stranger, RawAmount: "100000000", Decimals: 6},
			{AccountIndex: 2, Mint: f.mint, Owner: &customer, RawAmount: "0", Decimals: 6},
		},
		[]chainsolana.TokenBalance{
			{AccountIndex: 1, Mint: f.mint, Owner: &stranger, RawAmount: "0", Decimals: 6},
			{AccountIndex: 2, Mint: f.mint, Owner: &customer, RawAmount: "100000000", Decimals: 6},
		})
	_, named := confirmAndName(t, f.db, f.blockchainID, chainsolana.Stream, deposit)
	confirmed := named["transaction.confirmed"]
	if len(confirmed) != 1 || confirmed[0].Amount != "100" {
		t.Fatalf("the honest deposit named %+v, want the customer's 100", confirmed)
	}
	if ledger, wallet := f.tokenBalances(t); ledger != "100" || wallet != "100" {
		t.Fatalf("after a 100 deposit the ledger reads %s and the customer's balance %s, want 100 and 100",
			ledger, wallet)
	}
}
