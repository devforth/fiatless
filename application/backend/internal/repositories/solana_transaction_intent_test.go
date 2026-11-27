package repositories_test

import (
	"context"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	solanaSource      = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	solanaDestination = "3n1mGMhVXfgCLZrLTGDFrPeqZKgNBiRLpvSEVh4ANHrY"
)

type solanaIntentFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
	owner        string
	fence        int64
	generation   int64
}

func seedSolanaIntentFixture(t *testing.T) *solanaIntentFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Solana', 'SOL')`, coinID, "sol-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Solana', 'SOL', ?, true)`, chainID, "solana-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Solana intent test', 'SOL', 'devnet')`, blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "solana",
		Reference:      "EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
		NativeDecimals: 9, RequiredConfirmations: 1,
		ProvisioningReason: "solana intent test", VerificationSource: "test",
	}}, "solana-intent-test"); err != nil {
		t.Fatalf("provision the canonical Solana configuration: %v", err)
	}
	testutil.MustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type, main_address, main_derivation_path,
			activated_at, created_by, change_reason
		) VALUES (?, 'solana-local', 'slip10', 501, ?, 'm/44''/501''/0''/0''', now(), 'solana-intent-test', 'test')`,
		blockchainID, solanaSource)

	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}

	withdrawalID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			amount, raw_amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, 1, 2.5, '2.5', 'address', ?,
			'normal', 'queued', now(), 'solana-test', now(), now())`,
		withdrawalID, blockchainID, assetID, solanaDestination)

	owner := "solana-outbound-test"
	fence := claimOutboundWithdrawal(t, db, withdrawalID, owner)
	return &solanaIntentFixture{
		db: db, blockchainID: blockchainID, assetID: assetID,
		withdrawalID: withdrawalID, owner: owner, fence: fence, generation: 1,
	}
}

type solanaIntent struct {
	lastValid      int64
	signedAtHeight int64
	seed           byte
	// The treasury when nil; a nil *string writes none.
	feePayer any
	// An SPL transfer's; empty on a native one.
	mint string
}

func (f *solanaIntentFixture) sign(t *testing.T, intent solanaIntent) error {
	t.Helper()
	f.generation++
	intentID := uuid.New()
	digest := make([]byte, 32)
	digest[0] = intent.seed
	var feePayer any = solanaSource
	if intent.feePayer != nil {
		feePayer = intent.feePayer
	}
	if err := f.db.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, 'solana', '{}'::jsonb, ?, ?, ?,
			?, 'local-signer-v1', ?, now())
	`, intentID, f.withdrawalID, f.blockchainID,
		f.assetID, f.generation, f.fence,
		"0x"+strings.Repeat("0", 63)+string("0123456789abcdef"[intent.seed%16]),
		[]byte{intent.seed, 0x03}, digest,
		"local-chain-signer-binding-v1:"+f.blockchainID.String(), f.owner).Error; err != nil {
		t.Fatalf("seed the signed transaction intent: %v", err)
	}

	return f.db.Exec(`
		INSERT INTO solana_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, blockchain_id,
			last_valid_block_height, signed_at_block_height, fee_payer_address, token_mint
		) VALUES (?, ?, ?, ?, ?, ?, NULLIF(?, ''))
	`, intentID, f.withdrawalID, f.blockchainID, intent.lastValid, intent.signedAtHeight, feePayer, intent.mint).Error
}

// The asset decides the shape: a native payout's intent names no mint, or it would read as a token transfer.
func TestANativeSolanaIntentNamesNoMint(t *testing.T) {
	t.Parallel()
	f := seedSolanaIntentFixture(t)
	err := f.sign(t, solanaIntent{signedAtHeight: 100_000, lastValid: 100_100, seed: 1, mint: solanaDestination})
	testutil.RequireRefusal(t, err, "23514", "a native Solana intent names no mint", "a native intent with a mint")
	if err := f.sign(t, solanaIntent{signedAtHeight: 100_000, lastValid: 100_100, seed: 2}); err != nil {
		t.Fatalf("control: a native intent without one: %v", err)
	}
}

// The treasury pays the fee of every Solana send of ours, a sweep's too.
func TestASolanaIntentsFeePayerIsTheTreasury(t *testing.T) {
	t.Parallel()
	for name, payer := range map[string]any{"another account": solanaDestination, "nobody": (*string)(nil)} {
		t.Run(name, func(t *testing.T) {
			f := seedSolanaIntentFixture(t)
			err := f.sign(t, solanaIntent{signedAtHeight: 100_000, lastValid: 100_100, seed: 1, feePayer: payer})
			testutil.RequireRefusal(t, err, "23514", "solana_fee_payer_is_the_treasury", "a fee payer of "+name)
			if err := f.sign(t, solanaIntent{signedAtHeight: 100_000, lastValid: 100_100, seed: 2}); err != nil {
				t.Fatalf("control: the treasury as fee payer: %v", err)
			}
		})
	}
}

func (f *solanaIntentFixture) count(t *testing.T) int64 {
	t.Helper()
	var total int64
	if err := f.db.Raw(`
		SELECT count(*) FROM solana_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID).Row().Scan(&total); err != nil {
		t.Fatalf("count intents: %v", err)
	}
	return total
}

// Solana has no nonce: two signings with different blockhashes can both land, paying twice.
func TestASecondSolanaSigningIsRefusedWhileTheBlockhashIsValid(t *testing.T) {
	t.Parallel()
	f := seedSolanaIntentFixture(t)
	if err := f.sign(t, solanaIntent{
		signedAtHeight: 100_000, lastValid: 100_100, seed: 1,
	}); err != nil {
		t.Fatalf("first signing: %v", err)
	}
	err := f.sign(t, solanaIntent{
		signedAtHeight: 100_050, lastValid: 100_150, seed: 2,
	})
	if err == nil {
		t.Fatal("a second Solana transaction was accepted while the first could still land")
	}
	if !strings.Contains(err.Error(), "still valid") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
	if got := f.count(t); got != 1 {
		t.Fatalf("intents = %d, want only the first", got)
	}
}

// Past last_valid_block_height, and the 32 blocks the scanner may rewind above the block after it, the old tx can
// never land, so re-signing is safe (version 154).
func TestASolanaBlockhashThatAgedOutPermitsAReSign(t *testing.T) {
	t.Parallel()
	f := seedSolanaIntentFixture(t)
	if err := f.sign(t, solanaIntent{
		signedAtHeight: 100_000, lastValid: 100_100, seed: 1,
	}); err != nil {
		t.Fatalf("first signing: %v", err)
	}
	if err := f.sign(t, solanaIntent{
		signedAtHeight: 100_101 + 32, lastValid: 100_200, seed: 2,
	}); err != nil {
		t.Fatalf("re-signing after the blockhash aged out must be allowed: %v", err)
	}
	if got := f.count(t); got != 2 {
		t.Fatalf("intents = %d, want both", got)
	}
}

// Solana expires a blockhash after 150 blocks; a longer stored window would call a dead tx live.
func TestTheSolanaWindowCannotExceedTheProtocolsOwn(t *testing.T) {
	t.Parallel()
	for name, intent := range map[string]solanaIntent{
		"already closed": {signedAtHeight: 100_000, lastValid: 100_000, seed: 1},
		"behind":         {signedAtHeight: 100_000, lastValid: 99_999, seed: 1},
		"beyond 150":     {signedAtHeight: 100_000, lastValid: 100_151, seed: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := seedSolanaIntentFixture(t)
			err := f.sign(t, intent)
			if err == nil {
				t.Fatal("an unusable blockhash window was accepted")
			}
			if !strings.Contains(err.Error(), "ck_solana_transaction_intents_window") {
				t.Fatalf("refused for the wrong reason: %v", err)
			}
		})
	}
}

// base58 pubkeys are case significant.
func TestSolanaPubkeysAreNotCaseFolded(t *testing.T) {
	t.Parallel()
	f := seedSolanaIntentFixture(t)
	if !strings.ContainsAny(solanaSource, "ABCDEFGHJKLMNPQRSTUVWXYZ") ||
		!strings.ContainsAny(solanaSource, "abcdefghijkmnopqrstuvwxyz") {
		t.Fatal("the fixture pubkey is not mixed case, so it proves nothing")
	}
	if err := f.sign(t, solanaIntent{
		signedAtHeight: 100_000, lastValid: 100_100, seed: 1,
	}); err != nil {
		t.Fatalf("a mixed-case Solana pubkey was refused: %v", err)
	}
}

func TestASolanaIntentIsImmutable(t *testing.T) {
	t.Parallel()
	f := seedSolanaIntentFixture(t)
	if err := f.sign(t, solanaIntent{
		signedAtHeight: 100_000, lastValid: 100_100, seed: 1,
	}); err != nil {
		t.Fatalf("sign: %v", err)
	}
	for name, query := range map[string]string{
		"update": `UPDATE solana_transaction_intents SET rent_lamports = 1 WHERE withdrawal_id = ?`,
		"delete": `DELETE FROM solana_transaction_intents WHERE withdrawal_id = ?`,
	} {
		t.Run(name, func(t *testing.T) {
			err := f.db.Exec(query, f.withdrawalID).Error
			if err == nil || !strings.Contains(err.Error(), "immutable") {
				t.Fatalf("expected an immutability refusal, got %v", err)
			}
		})
	}
}
