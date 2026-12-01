package solanaoutbound

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/btcsuite/btcd/address/v2/base58"
	"github.com/gagliardetto/solana-go"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

// Real-shaped base58 pubkeys, CASE SIGNIFICANT.
const (
	sourcePubkey      = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	destinationPubkey = "3n1mGMhVXfgCLZrLTGDFrPeqZKgNBiRLpvSEVh4ANHrY"
	testBlockhash     = "EkSnNWid2cvwEVnVx9aBqawnmiCNiDgp3gUdkDPTKN1N"
)

// Deliberately unlike the test block heights: slots and heights are different counters.
const watermarkSlot = 500_000

type fakeSigner struct {
	address string
	seen    TransferPlan
	seq     byte
}

func (s *fakeSigner) Address() string { return s.address }

func (s *fakeSigner) Sign(plan TransferPlan) (string, string, error) {
	s.seen = plan
	s.seq++
	raw := make([]byte, 64)
	raw[0] = s.seq
	raw[63] = 0x7f
	// Distinct bytes per signing: signed_transaction_intents is unique on their digest.
	return base64.StdEncoding.EncodeToString([]byte{1, s.seq}), base58.Encode(raw), nil
}

type fixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	// assetID is the withdrawal's asset; fee and rent are always paid in nativeAssetID.
	assetID       uuid.UUID
	nativeAssetID uuid.UUID
	mint          string
	withdrawalID  uuid.UUID
	store         *Store
	signer        *fakeSigner
	// The allowlist revision the scanner decoded with: the latest when zero.
	scannedRevision int64
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := newNetworkFixture(t)
	f.withdrawalID = f.seedWithdrawal(t, f.assetID, 1, destinationPubkey)
	return f
}

func newNetworkFixture(t *testing.T) *fixture {
	t.Helper()
	return newNetworkFixtureFor(t, sourcePubkey)
}

// The network's treasury is bound at the given address, which signs as the fixture's signer.
func newNetworkFixtureFor(t *testing.T, treasury string) *fixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Solana', 'SOL')`, coinID, "sol-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Solana', 'SOL', ?, true)`, chainID, "solana-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Solana outbound test', 'SOL', 'devnet')`, blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "solana",
		Reference:      "EtWTRABZaYq6iMfeYKouRu166VU2xqa1",
		NativeDecimals: 9, RequiredConfirmations: 1,
		ProvisioningReason: "solana outbound test", VerificationSource: "test",
	}}, "solana-outbound-test"); err != nil {
		t.Fatalf("provision: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'ed25519', 501, ?, 'm/44h/501h/0h', now(), 'test', 'fixture')`,
		blockchainID, treasury)

	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	f := &fixture{
		db: db, blockchainID: blockchainID, assetID: assetID, nativeAssetID: assetID,
		signer: &fakeSigner{address: treasury},
	}
	f.seedCheckpoint(t)
	f.seedAccount(t, assetID)
	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("build the store: %v", err)
	}
	f.store = store
	return f
}

// The scanner's newest block is testBlockhash's, at height scannedHeight: what the worker signs under.
const scannedHeight = 100_000

// The deepest rewind the Solana scanner follows (SOLANA_CANONICAL_MAX_REORG_DEPTH's ceiling), which absence waits out.
const rewindMargin = 32

// The first scanned height that proves absent an intent valid through 100,100: the block past its expiry, with the
// deepest rewind above it (migration 146).
const pastExpiry = 100_101 + rewindMargin

func (f *fixture) seedCheckpoint(t *testing.T) {
	t.Helper()
	hash := hexBlockhash(testBlockhash)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, metadata, created_at, updated_at
		) VALUES (?, ?, ?, ?, NULL, now(), 'canonical', 'confirmed',
			jsonb_build_object('block_height', ?::bigint), now(), now())`,
		blockID, f.blockchainID, watermarkSlot, hash, scannedHeight)
	mustExec(t, f.db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash,
			allowlist_revision, version, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:solana:canonical:v1', ?, ?, ?, 1, 1, ?, ?,
			now(), clock_timestamp(), false, 0, now(), now())`,
		uuid.New(), f.blockchainID, watermarkSlot+1, blockID, hash,
		watermarkSlot, hash)
}

// Solana rows hold 0x-hex.
func hexBlockhash(blockhash string) string {
	raw := solana.MustHashFromBase58(blockhash)
	return "0x" + hex.EncodeToString(raw[:])
}

// The scanner reads every block up to height, one height each past its parent's as it requires, and holds the last
// as its newest; returns that block's blockhash.
func (f *fixture) advanceScanner(t *testing.T, height uint64) string {
	t.Helper()
	tip, err := strconv.ParseUint(f.scalar(t, `
		SELECT COALESCE(block.metadata->>'block_height', '0')
		  FROM chain_sync_checkpoints AS checkpoint JOIN chain_blocks AS block ON block.id = checkpoint.last_block_id
		 WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = 'live:solana:canonical:v1'`, f.blockchainID), 10, 64)
	if err != nil || tip >= height {
		t.Fatalf("the scanner's newest block is at height %d (%v), not below %d", tip, err, height)
	}
	var blockhash string
	for next := tip + 1; next <= height; next++ {
		blockhash = f.readNextBlock(t, next)
	}
	return blockhash
}

func (f *fixture) readNextBlock(t *testing.T, height uint64) string {
	t.Helper()
	digest := sha256.Sum256(fmt.Appendf(nil, "block at height %d", height))
	blockhash := solana.HashFromBytes(digest[:]).String()
	blockID, hash := uuid.New(), hexBlockhash(blockhash)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, metadata, created_at, updated_at
		) SELECT ?, checkpoint.blockchain_id, checkpoint.next_position, ?, checkpoint.last_block_hash, now(),
			'canonical', 'confirmed', jsonb_build_object('block_height', ?::bigint), now(), now()
		    FROM chain_sync_checkpoints AS checkpoint
		   WHERE checkpoint.blockchain_id = ? AND checkpoint.stream = 'live:solana:canonical:v1'`,
		blockID, hash, height, f.blockchainID)
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET observed_position = next_position, observed_hash = ?, next_position = next_position + 1,
		       last_block_id = ?, last_block_hash = ?, last_successful_scan_at = clock_timestamp(),
		       node_heads_observed_at = clock_timestamp(), updated_at = now()
		 WHERE blockchain_id = ? AND stream = 'live:solana:canonical:v1'`,
		hash, blockID, hash, f.blockchainID)
	return blockhash
}

func (f *fixture) ingestion(height uint64) IngestionHorizon {
	return IngestionHorizon{Slot: watermarkSlot, BlockHeight: height}
}

func (f *fixture) seedAccount(t *testing.T, assetID uuid.UUID) {
	t.Helper()
	accountID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO project_asset_accounts (
			id, blockchain_id, chain_asset_id, status, created_at, updated_at
		) VALUES (?, ?, ?, 'active', now(), now())`,
		accountID, f.blockchainID, assetID)
	f.creditAccount(t, accountID, assetID, "100")
}

func (f *fixture) credit(t *testing.T, assetID uuid.UUID, amount string) {
	t.Helper()
	var accountID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM project_asset_accounts
		 WHERE blockchain_id = ? AND chain_asset_id = ?
	`, f.blockchainID, assetID).Row().Scan(&accountID); err != nil {
		t.Fatalf("load the asset account: %v", err)
	}
	f.creditAccount(t, accountID, assetID, amount)
}

func (f *fixture) creditAccount(
	t *testing.T, accountID, assetID uuid.UUID, amount string,
) {
	t.Helper()
	auditID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at
		) VALUES (?, 'admin_user', 'operator@example.test',
			'outbound.balance.adjustment', 'project_asset_account', ?,
			'{"safe":true}'::jsonb, now())`,
		auditID, uuid.NewString())
	mustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at
		) VALUES (?, ?, ?, ?, 'credit', ?::numeric, ?, 'adjustment',
			'operator_adjustment', ?, 'operator@example.test', now())`,
		uuid.New(), accountID, f.blockchainID, assetID,
		amount, amount, auditID)
}

func (f *fixture) seedWithdrawal(
	t *testing.T, assetID uuid.UUID, revision int64, destination string,
) uuid.UUID {
	t.Helper()
	return f.seedWithdrawalOf(t, assetID, revision, destination, "2.5", f.destinationType())
}

// Both spellings mean an owner address, which the SPL derivation depends on.
func (f *fixture) destinationType() string {
	if f.mint == "" {
		return "address"
	}
	return "wallet_owner"
}

func (f *fixture) seedWithdrawalOf(
	t *testing.T, assetID uuid.UUID, revision int64,
	destination, amount, destinationType string,
) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at, requested_by,
			created_at, updated_at, external_id
		) VALUES (?, ?, ?, ?, ?::numeric, ?, ?, ?,
			'normal', 'queued', 10, now(), 'solana-test', now(), now(), gen_random_uuid()::text)`,
		id, f.blockchainID, assetID, revision,
		amount, amount, destinationType, destination)
	return id
}

// Replaces rather than adds: Claim takes the oldest queued row, so a second one would go unexercised.
func (f *fixture) replaceWithdrawal(t *testing.T, amount string) {
	t.Helper()
	var revision int64
	if err := f.db.Raw(`
		DELETE FROM withdrawals WHERE id = ? RETURNING allowlist_revision
	`, f.withdrawalID).Row().Scan(&revision); err != nil {
		t.Fatalf("replace the fixture withdrawal: %v", err)
	}
	f.withdrawalID = f.seedWithdrawalOf(
		t, f.assetID, revision, destinationPubkey, amount, f.destinationType())
}

func (f *fixture) claim(t *testing.T) *Execution {
	t.Helper()
	execution, err := f.store.Claim(
		context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, 5*time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return execution
}

func (f *fixture) request(height, lastValid uint64) SigningRequest {
	return SigningRequest{
		Window: BlockhashWindow{
			Blockhash: testBlockhash, CurrentHeight: height,
			LastValidBlockHeight: lastValid,
		},
		FeeLamports: 5000, ProviderID: "solana-rpc",
	}
}

func (f *fixture) scalar(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Row().Scan(&value); err != nil {
		t.Fatalf("scalar: %v", err)
	}
	return value
}

func mustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %q: %v", strings.Fields(query)[0], err)
	}
}

func TestASolanaWithdrawalSignsAndNormalisesItsSignature(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	if execution.AmountAtomic != 2_500_000_000 {
		t.Fatalf("amount = %d lamports, want 2500000000", execution.AmountAtomic)
	}
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(100_000, 100_100))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// 64 bytes of signature is 128 hex characters plus the 0x prefix.
	if len(prepared.TxHash) != 130 || !strings.HasPrefix(prepared.TxHash, "0x") ||
		prepared.TxHash != strings.ToLower(prepared.TxHash) {
		t.Fatalf("tx hash %q is not a 0x-prefixed lowercase 64-byte signature", prepared.TxHash)
	}
	if f.signer.seen.Blockhash != testBlockhash {
		t.Fatalf("signed against blockhash %q, want the one from the window", f.signer.seen.Blockhash)
	}
	if f.signer.seen.From != sourcePubkey || f.signer.seen.To != destinationPubkey {
		t.Fatalf("signed the wrong transfer: %+v", f.signer.seen)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM solana_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "1" {
		t.Fatalf("solana intents = %s, want 1", got)
	}
}

func TestAFailedSolanaSendStaysInSigning(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(100_000, 100_100))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAmbiguous, "", errors.New("connection reset")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "signing" {
		t.Fatalf("withdrawal is %s after an unknown send, want it held in signing", got)
	}
	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("a held withdrawal was claimable again: %v", err)
	}
}

// Leaves the withdrawal in `signing` after an ambiguous send.
func (f *fixture) held(t *testing.T, height, lastValid uint64) PreparedTransaction {
	t.Helper()
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(height, lastValid))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAmbiguous, "", errors.New("connection reset")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	return prepared
}

// Also records the height on the checkpoint block, where the schema's own proof reads it.
func (f *fixture) recover(t *testing.T, currentHeight, ingestedHeight uint64) error {
	t.Helper()
	f.recordIngestedHeight(t, ingestedHeight)
	return f.store.RecoverExpired(context.Background(), "recovery",
		[]uuid.UUID{f.blockchainID}, currentHeight, f.ingestion(ingestedHeight), time.Second)
}

func (f *fixture) recordIngestedHeight(t *testing.T, height uint64) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE chain_blocks
		   SET metadata = metadata || jsonb_build_object('block_height', ?::bigint)
		 WHERE id = (SELECT last_block_id FROM chain_sync_checkpoints
		              WHERE blockchain_id = ? AND stream = 'live:solana:canonical:v1')`,
		height, f.blockchainID)
}

// A block from before the source recorded heights: it proves nothing and anchors no signing.
func (f *fixture) recordNoHeight(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE chain_blocks SET metadata = metadata - 'block_height'
		 WHERE id = (SELECT last_block_id FROM chain_sync_checkpoints
		              WHERE blockchain_id = ? AND stream = 'live:solana:canonical:v1')`, f.blockchainID)
}

func (f *fixture) status(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID)
}

func TestRecoveryWaitsForTheBlockhashToAgeOut(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)

	if err := f.recover(t, 100_050, 100_050); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery acted while the blockhash was still valid: %v", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want still signing", got)
	}

	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("recovery after the blockhash aged out: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s after recovery, want queued", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "0" {
		t.Fatalf("active holds = %s after recovery, want none released", got)
	}
}

// A healthy but lagging scanner's silence proves nothing, however fresh its wall clock.
func TestRecoveryRefusesWhileIngestionLagsTheHorizon(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)

	if err := f.recover(t, pastExpiry, 100_000); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery trusted a lagging scanner's silence: %v", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want held until ingestion passes the horizon", got)
	}

	if err := f.recover(t, pastExpiry, 100_099); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery acted one block short of the horizon: %v", err)
	}
	// The cluster still includes it in the block one past lastValidBlockHeight (151 blockhashes back).
	if err := f.recover(t, pastExpiry, 100_100); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery acted with the expiry's own block read and the one past it unread: %v", err)
	}
	// Read, but a rewind can still replace it with one carrying the transfer.
	if err := f.recover(t, pastExpiry, pastExpiry-1); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery acted with the block past the expiry %d blocks deep: %v", rewindMargin-1, err)
	}

	if err := f.recover(t, pastExpiry, pastExpiry); err != nil {
		t.Fatalf("recovery once ingestion passed the horizon: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s, want queued once the absence was provable", got)
	}
}

func TestRecoveryRefusesWhenTheScannerIsHalted(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET halted_at = clock_timestamp(), halt_reason = 'node_head_hash_mismatch'
		 WHERE blockchain_id = ?`, f.blockchainID)

	if _, err := f.store.scannedHorizon(
		context.Background(), []uuid.UUID{f.blockchainID}); !errors.Is(err, ErrStillLive) {
		t.Fatalf("a halted checkpoint yielded a watermark: %v", err)
	}
	if err := f.recover(t, pastExpiry, pastExpiry); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery ran against a halted scanner: %v", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want held while the scanner is halted", got)
	}
}

func TestALandedSolanaTransactionIsAdoptedByHash(t *testing.T) {
	f := newFixture(t)
	prepared := f.held(t, 100_000, 100_100)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)

	if err := f.store.AdoptLanded(
		context.Background(), []uuid.UUID{f.blockchainID}); err != nil {
		t.Fatalf("adopt: %v", err)
	}
	if got := f.status(t); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want broadcast", got)
	}
	if got := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != prepared.TxHash {
		t.Fatalf("adopted hash %s, want the one that landed %s", got, prepared.TxHash)
	}
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle an adopted transaction: %v", err)
	}
	if got := f.status(t); got != "confirmed" {
		t.Fatalf("withdrawal is %s after settling an adopted transaction, want confirmed", got)
	}
}

func TestRecoveryNeverRequeuesALandedTransaction(t *testing.T) {
	f := newFixture(t)
	prepared := f.held(t, 100_000, 100_100)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)

	if err := f.recover(t, pastExpiry, pastExpiry); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery requeued a withdrawal whose transaction landed: %v", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want left for adoption", got)
	}
}

// Bypasses every lane guard, so only the database can stop a second signing.
func (f *fixture) requeueBehindTheGuards(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE withdrawals
		   SET status = 'queued', next_attempt_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
}

func TestTheDatabaseRefusesASecondLiveSolanaIntent(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)
	f.requeueBehindTheGuards(t)

	execution := f.claim(t)
	_, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(100_050, 100_150))
	assertPostgresRefusal(t, err, "55000", "whose blockhash is still valid")
}

func TestTheDatabaseRefusesASecondIntentAfterOneLanded(t *testing.T) {
	f := newFixture(t)
	prepared := f.held(t, 100_000, 100_100)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)
	f.requeueBehindTheGuards(t)

	execution := f.claim(t)
	_, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(100_200, 100_300))
	assertPostgresRefusal(t, err, "55000", "on chain")
}

func assertPostgresRefusal(t *testing.T, err error, code, message string) {
	t.Helper()
	var postgresError *pgconn.PgError
	if !errors.As(err, &postgresError) {
		t.Fatalf("error = %T %v, want a postgres refusal", err, err)
	}
	if postgresError.Code != code || !strings.Contains(postgresError.Message, message) {
		t.Fatalf("refused with SQLSTATE %s %q, want %s containing %q",
			postgresError.Code, postgresError.Message, code, message)
	}
}

func TestSolanaSettlesAnAcceptedSend(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(100_000, 100_100))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAccepted, "sig", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)

	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM project_asset_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("settlement postings = %s, want principal and network fee", got)
	}
}

func (f *fixture) observeInclusion(t *testing.T, txHash string, feeLamports int64) {
	t.Helper()
	f.observeVerdict(t, txHash, feeLamports, true, true)
}

// The fee effect is still written: a failed transaction still burned its fee.
func (f *fixture) observeFailedInclusion(t *testing.T, txHash string, feeLamports int64) {
	t.Helper()
	f.observeVerdict(t, txHash, feeLamports, false, false)
}

func (f *fixture) observeVerdict(
	t *testing.T, txHash string, feeLamports int64, succeeded, moved bool,
) {
	t.Helper()
	blockHash := "0x" + strings.Repeat("8c", 32)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 11, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, blockHash, "0x"+strings.Repeat("8d", 32))
	var policyID uuid.UUID
	var required, version int
	if err := f.db.Raw(`
		SELECT head.policy_id, policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?
	`, f.blockchainID).Row().Scan(&policyID, &required, &version); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}
	feeDisplay := decimal.NewFromInt(feeLamports).Shift(-lamportDecimals).String()
	txID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 11, ?, 'confirmed', ?, ?, ?::numeric, ?,
			?, ?, 'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, blockID, blockHash, succeeded, sourcePubkey,
		feeDisplay, strconv.FormatInt(feeLamports, 10), policyID, version, required, required)
	if moved {
		testutil.RecordPayoutTransfer(t, f.db, txID)
	}

	// Solana attributes the fee to the payer, so settlement needs this fee effect. The scanner stamps its revision.
	eventID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, 11, ?, ?, ?, ?, 'solana_transaction_fee', 'node', 'canonical',
			'finalized', COALESCE(NULLIF(?, 0),
			    (SELECT max(revision) FROM asset_allowlist_revisions WHERE blockchain_id = ?)),
			now(), now(), now())`,
		eventID, f.blockchainID, blockID, blockHash, txID,
		"solana:"+txHash+":fee", txHash, f.scannedRevision, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, (-?::numeric), ?, 'fee')`,
		uuid.New(), f.blockchainID, eventID, "payer:"+sourcePubkey,
		f.nativeAssetID, sourcePubkey, feeDisplay,
		"-"+strconv.FormatInt(feeLamports, 10))
}

func TestALandedTransactionIsNotAdoptedFromUnderALiveSender(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(100_000, 100_100))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// No Broadcast: the attempt stays 'started', as for a worker still waiting on its send.
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)

	if err := f.store.AdoptLanded(
		context.Background(), []uuid.UUID{f.blockchainID}); !errors.Is(err, ErrStillLive) {
		t.Fatalf("adoption under a live sender = %v, want ErrStillLive", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want it left with its sender", got)
	}
}
