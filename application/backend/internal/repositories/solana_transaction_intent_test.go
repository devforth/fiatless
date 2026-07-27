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

// Real-shaped Solana pubkeys. base58, CASE SIGNIFICANT — which is why nothing in
// migration 46 folds them.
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
	mustExecTron(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Solana', 'SOL', true)`, coinID, "sol-"+suffix)
	mustExecTron(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Solana', 'SOL', ?, true)`, chainID, "solana-"+suffix, coinID)
	mustExecTron(t, db, `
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

	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}

	withdrawalID := uuid.New()
	mustExecTron(t, db, `
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'treasury', 2.5, '2.5', 'address', ?,
			'normal', 'queued', now(), 'solana-test', now(), now())`,
		withdrawalID, outboundDefaultProjectID, blockchainID, assetID, solanaDestination)

	owner := "solana-outbound-test"
	fence := claimOutboundWithdrawal(t, db, withdrawalID, owner)
	return &solanaIntentFixture{
		db: db, blockchainID: blockchainID, assetID: assetID,
		withdrawalID: withdrawalID, owner: owner, fence: fence, generation: 1,
	}
}

type solanaIntent struct {
	blockhash      string
	lastValid      int64
	signedAtHeight int64
	seed           byte
}

func (f *solanaIntentFixture) sign(t *testing.T, intent solanaIntent) error {
	t.Helper()
	f.generation++
	intentID := uuid.New()
	digest := make([]byte, 32)
	digest[0] = intent.seed
	blockhash := intent.blockhash
	if blockhash == "" {
		blockhash = solanaSource
	}
	if err := f.db.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, project_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'solana', '{}'::jsonb, ?, ?, ?,
			'solana-binary-v1', ?, 'local-signer-v1', ?, now())
	`, intentID, f.withdrawalID, outboundDefaultProjectID, f.blockchainID,
		f.assetID, f.generation, f.fence,
		"0x"+strings.Repeat("0", 63)+string("0123456789abcdef"[intent.seed%16]),
		[]byte{intent.seed, 0x03}, digest,
		"local-chain-signer-binding-v1:"+f.blockchainID.String(), f.owner).Error; err != nil {
		t.Fatalf("seed the signed transaction intent: %v", err)
	}

	return f.db.Exec(`
		INSERT INTO solana_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, project_id, blockchain_id,
			recent_blockhash, last_valid_block_height, signed_at_block_height,
			source_address, destination_address, amount_lamports, fee_lamports
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, 2500000000, 5000)
	`, intentID, f.withdrawalID, outboundDefaultProjectID, f.blockchainID,
		blockhash, intent.lastValid, intent.signedAtHeight,
		solanaSource, solanaDestination).Error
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

func TestSolanaIntentMigration46RoundTrip(t *testing.T) {
	f := seedSolanaIntentFixture(t)
	if err := f.sign(t, solanaIntent{
		signedAtHeight: 100_000, lastValid: 100_100, seed: 1,
	}); err != nil {
		t.Fatalf("sign a Solana intent: %v", err)
	}
	if got := f.count(t); got != 1 {
		t.Fatalf("intents = %d, want 1", got)
	}
}

// TestASecondSolanaSigningIsRefusedWhileTheBlockhashIsValid is the single-send
// rule, and it is Tron's rather than EVM's.
//
// Solana has no nonce. Two signings commit to different blockhashes and are two
// independently includable transactions — the cluster accepts both and the
// withdrawal is paid twice. Nothing on chain prevents that, so this refusal is
// the only thing that does.
func TestASecondSolanaSigningIsRefusedWhileTheBlockhashIsValid(t *testing.T) {
	f := seedSolanaIntentFixture(t)
	if err := f.sign(t, solanaIntent{
		signedAtHeight: 100_000, lastValid: 100_100, seed: 1,
	}); err != nil {
		t.Fatalf("first signing: %v", err)
	}
	// Height 100_050 is still inside the first intent's window.
	err := f.sign(t, solanaIntent{
		blockhash: solanaDestination, signedAtHeight: 100_050, lastValid: 100_150, seed: 2,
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

// TestASolanaBlockhashThatAgedOutPermitsAReSign is the definitive proof of
// non-delivery. Once the cluster's height passes last_valid_block_height, no
// validator will ever accept that transaction — refusing to re-sign after it
// would strand the withdrawal forever.
func TestASolanaBlockhashThatAgedOutPermitsAReSign(t *testing.T) {
	f := seedSolanaIntentFixture(t)
	if err := f.sign(t, solanaIntent{
		signedAtHeight: 100_000, lastValid: 100_100, seed: 1,
	}); err != nil {
		t.Fatalf("first signing: %v", err)
	}
	if err := f.sign(t, solanaIntent{
		blockhash: solanaDestination, signedAtHeight: 100_101, lastValid: 100_200, seed: 2,
	}); err != nil {
		t.Fatalf("re-signing after the blockhash aged out must be allowed: %v", err)
	}
	if got := f.count(t); got != 2 {
		t.Fatalf("intents = %d, want both", got)
	}
}

// TestTheSolanaWindowCannotExceedTheProtocolsOwn. Solana expires a blockhash
// after 150 blocks. A stored window beyond that would claim a transaction is
// still live when the cluster has already rejected it — turning a provable
// non-send back into a guess, and stranding the withdrawal behind a phantom.
func TestTheSolanaWindowCannotExceedTheProtocolsOwn(t *testing.T) {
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

// TestSolanaPubkeysAreNotCaseFolded. base58 pubkeys are case significant; a CHECK
// admitting only one case would refuse legitimate addresses.
func TestSolanaPubkeysAreNotCaseFolded(t *testing.T) {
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

// TestASolanaIntentIsImmutable.
func TestASolanaIntentIsImmutable(t *testing.T) {
	f := seedSolanaIntentFixture(t)
	if err := f.sign(t, solanaIntent{
		signedAtHeight: 100_000, lastValid: 100_100, seed: 1,
	}); err != nil {
		t.Fatalf("sign: %v", err)
	}
	for name, query := range map[string]string{
		"update": `UPDATE solana_transaction_intents SET fee_lamports = 1 WHERE withdrawal_id = ?`,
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
