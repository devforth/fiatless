package solanaoutbound

import (
	"context"
	"encoding/base64"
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

var defaultProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// Real-shaped base58 pubkeys, CASE SIGNIFICANT.
const (
	sourcePubkey      = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
	destinationPubkey = "3n1mGMhVXfgCLZrLTGDFrPeqZKgNBiRLpvSEVh4ANHrY"
	testBlockhash     = "EkSnNWid2cvwEVnVx9aBqawnmiCNiDgp3gUdkDPTKN1N"
)

// watermarkSlot is the slot the fixture's canonical checkpoint has ingested
// through. It is deliberately nothing like the block heights the tests use:
// a slot and a block height are different counters, and a fixture that let them
// look interchangeable would pass on code that treated them as such.
const watermarkSlot = 500_000

// fakeSigner returns a deterministic base64 transaction and a real 64-byte
// base58 signature, which is what the lane must normalise to 0x-hex.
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
	// Distinct bytes per signing. Two signings ARE two different transactions,
	// and signed_transaction_intents is unique on their digest.
	return base64.StdEncoding.EncodeToString([]byte{1, s.seq}), base58.Encode(raw), nil
}

type fixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	// assetID is the WITHDRAWAL's asset, which is the native one only for a
	// native fixture. nativeAssetID is always SOL: the network fee and any
	// account rent are paid in it whatever is being withdrawn.
	assetID       uuid.UUID
	nativeAssetID uuid.UUID
	// mint is empty unless this fixture withdraws an SPL token.
	mint         string
	withdrawalID uuid.UUID
	store        *Store
	signer       *fakeSigner
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	f := newNetworkFixture(t)
	f.withdrawalID = f.seedWithdrawal(t, f.assetID, 1, destinationPubkey)
	return f
}

// newNetworkFixture is everything a Solana withdrawal needs except the
// withdrawal: the network, its signer binding, a healthy checkpoint and a
// funded native project account.
func newNetworkFixture(t *testing.T) *fixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Solana', 'SOL', true)`, coinID, "sol-"+suffix)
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
		blockchainID, sourcePubkey)

	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}
	f := &fixture{
		db: db, blockchainID: blockchainID, assetID: assetID, nativeAssetID: assetID,
		signer: &fakeSigner{address: sourcePubkey},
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

// seedCheckpoint writes a healthy canonical checkpoint that has ingested
// through watermarkSlot: not stale, not halted, and reporting in right now.
//
// Every recovery test starts from this state on purpose. A scanner that looks
// perfectly alive and is simply BEHIND is the case the lane used to get wrong.
func (f *fixture) seedCheckpoint(t *testing.T) {
	t.Helper()
	hash := "0x" + strings.Repeat("1", 64)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, NULL, now(), 'canonical', 'confirmed', now(), now())`,
		blockID, f.blockchainID, watermarkSlot, hash)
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

// ingestion states how far ingestion has read, at the fixture's own watermark
// slot. height is what that slot's block height is claimed to be.
func (f *fixture) ingestion(height uint64) IngestionHorizon {
	return IngestionHorizon{Slot: watermarkSlot, BlockHeight: height}
}

func (f *fixture) seedAccount(t *testing.T, assetID uuid.UUID) {
	t.Helper()
	accountID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'active', now(), now())`,
		accountID, defaultProjectID, f.blockchainID, assetID)
	f.creditAccount(t, accountID, assetID, "100")
}

// credit tops one asset account up. A reservation is refused unless the
// project's CONFIRMED balance covers it, so a test about a large amount has to
// fund a large amount — hardcoding the balance would be testing the fixture.
func (f *fixture) credit(t *testing.T, assetID uuid.UUID, amount string) {
	t.Helper()
	var accountID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM project_asset_accounts
		 WHERE project_id = ? AND blockchain_id = ? AND chain_asset_id = ?
	`, defaultProjectID, f.blockchainID, assetID).Row().Scan(&accountID); err != nil {
		t.Fatalf("load the project asset account: %v", err)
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
			id, project_id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at
		) VALUES (?, ?, 'admin_user', 'operator@example.test',
			'outbound.balance.adjustment', 'project_asset_account', ?,
			'{"safe":true}'::jsonb, now())`,
		auditID, defaultProjectID, uuid.NewString())
	mustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at
		) VALUES (?, ?, ?, ?, ?, 'credit', ?::numeric, ?, 'adjustment',
			'operator_adjustment', ?, 'operator@example.test', now())`,
		uuid.New(), accountID, defaultProjectID, f.blockchainID, assetID,
		amount, amount, auditID)
}

func (f *fixture) seedWithdrawal(
	t *testing.T, assetID uuid.UUID, revision int64, destination string,
) uuid.UUID {
	t.Helper()
	return f.seedWithdrawalOf(t, assetID, revision, destination, "2.5", f.destinationType())
}

// destinationType is what the API stores for this fixture's asset: `address` for
// native SOL, `wallet_owner` for a token. Both mean the same thing — an OWNER
// address — which is the property the SPL derivation depends on and which
// migration 67 is what actually guarantees.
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
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at, requested_by,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, 'treasury', ?::numeric, ?, ?, ?,
			'normal', 'queued', 10, now(), 'solana-test', now(), now())`,
		id, defaultProjectID, f.blockchainID, assetID, revision,
		amount, amount, destinationType, destination)
	return id
}

// replaceWithdrawal makes `amount` the fixture's ONLY queued withdrawal.
//
// Claim takes the oldest queued row, so seeding a second one alongside the
// fixture's own would silently exercise the first — a test that then passes
// against exactly the code it means to break.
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

// TestASolanaWithdrawalSignsAndNormalisesItsSignature.
//
// Solana reports signatures in base58; this database stores 0x-hex. The lane
// reuses ingestion's own normaliser rather than writing a second one, because
// settlement joins the two and a drift would mean a settled withdrawal never
// matching its own transaction.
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

// TestAFailedSolanaSendStaysInSigning is the behaviour that separates this lane
// from XRPL's and Bitcoin's.
//
// Those two requeue immediately because a retry is mutually exclusive with the
// original. Solana has no nonce: a retry takes a FRESH blockhash and is a second,
// independently includable transaction. So the withdrawal must stay put until the
// window closes — requeuing here would either be refused by migration 46 or, but
// for that guard, pay twice.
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
	// And it is NOT claimable — which is the point: no second blockhash yet.
	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("a held withdrawal was claimable again: %v", err)
	}
}

// held signs one transaction and leaves the withdrawal in `signing` after a send
// whose outcome is unknown — the state every recovery question is asked about.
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

// recover runs one recovery cycle with the node claiming currentHeight and
// ingestion having read a block of ingestedHeight at the watermark slot. The
// height is also recorded on the checkpoint's block, as the Solana source does
// (chain_blocks.metadata->>'block_height'): the schema's own proof reads it
// there, and the lane must never offer a requeue the schema refuses.
func (f *fixture) recover(t *testing.T, currentHeight, ingestedHeight uint64) error {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE chain_blocks
		   SET metadata = metadata || jsonb_build_object('block_height', ?::bigint)
		 WHERE id = (SELECT last_block_id FROM chain_sync_checkpoints
		              WHERE blockchain_id = ? AND stream = 'live:solana:canonical:v1')`,
		ingestedHeight, f.blockchainID)
	return f.store.RecoverExpired(context.Background(), "recovery",
		[]uuid.UUID{f.blockchainID}, currentHeight, f.ingestion(ingestedHeight), time.Second)
}

func (f *fixture) status(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID)
}

// TestRecoveryWaitsForTheBlockhashToAgeOut.
func TestRecoveryWaitsForTheBlockhashToAgeOut(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)

	// Still inside the window: nothing may be concluded.
	if err := f.recover(t, 100_050, 100_050); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery acted while the blockhash was still valid: %v", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want still signing", got)
	}

	// Past the window, and ingestion has read past it too.
	if err := f.recover(t, 100_101, 100_101); err != nil {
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

// TestRecoveryRefusesWhileIngestionLagsTheHorizon is the regression.
//
// The scanner here is perfectly healthy: not stale, not halted, reporting in
// this instant. It is merely BEHIND — it has not yet read the blocks the signed
// transaction could have been included in. Its silence about that hash therefore
// says nothing, and the lane used to read it as proof of non-delivery because the
// checkpoint's WALL CLOCK looked fresh. Requeueing on that re-signs against a new
// blockhash, which on this chain is a second independently includable
// transaction: the customer is paid twice.
func TestRecoveryRefusesWhileIngestionLagsTheHorizon(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)

	// The cluster is past the window, so the transaction is dead to the future.
	// Whether it already landed is exactly what ingestion has not read far
	// enough to say.
	if err := f.recover(t, 100_101, 100_000); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery trusted a lagging scanner's silence: %v", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want held until ingestion passes the horizon", got)
	}

	// One block short is still short.
	if err := f.recover(t, 100_101, 100_099); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery acted one block short of the horizon: %v", err)
	}

	// Ingestion has now read the last block the transaction could have been in,
	// and no chain transaction carries its hash. Nothing else changed.
	if err := f.recover(t, 100_101, 100_100); err != nil {
		t.Fatalf("recovery once ingestion passed the horizon: %v", err)
	}
	if got := f.status(t); got != "queued" {
		t.Fatalf("withdrawal is %s, want queued once the absence was provable", got)
	}
}

// TestRecoveryRefusesWhenTheScannerIsHalted.
//
// A halted scanner stopped because it could not trust what it was reading, so
// its watermark is not usable as a horizon at all.
func TestRecoveryRefusesWhenTheScannerIsHalted(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET halted_at = clock_timestamp(), halt_reason = 'node_head_hash_mismatch'
		 WHERE blockchain_id = ?`, f.blockchainID)

	if _, err := f.store.IngestedSlot(
		context.Background(), []uuid.UUID{f.blockchainID}); !errors.Is(err, ErrStillLive) {
		t.Fatalf("a halted checkpoint yielded a watermark: %v", err)
	}
	// Even handed a horizon that would otherwise pass.
	if err := f.recover(t, 100_101, 100_100); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery ran against a halted scanner: %v", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want held while the scanner is halted", got)
	}
}

// TestALandedSolanaTransactionIsAdoptedByHash.
//
// The chain answered the question, so nothing waits for a timeout: the exact
// hash that landed becomes the withdrawal's, and it settles from there.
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
	// And it settles from there, which is the whole point of adopting it.
	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle an adopted transaction: %v", err)
	}
	if got := f.status(t); got != "confirmed" {
		t.Fatalf("withdrawal is %s after settling an adopted transaction, want confirmed", got)
	}
}

// TestRecoveryNeverRequeuesALandedTransaction.
//
// The hash-absence half of the proof, isolated: the window has closed and
// ingestion has read past it, and the transaction is still on chain.
func TestRecoveryNeverRequeuesALandedTransaction(t *testing.T) {
	f := newFixture(t)
	prepared := f.held(t, 100_000, 100_100)
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)

	if err := f.recover(t, 100_101, 100_100); !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery requeued a withdrawal whose transaction landed: %v", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want left for adoption", got)
	}
}

// requeueBehindTheGuards puts the withdrawal back in the queue without any of
// the proofs recovery demands.
//
// Nothing in this lane may do this, which is the point: the two tests below ask
// what stops a SECOND signing when the code that is supposed to has already
// failed. The answer has to be the database.
func (f *fixture) requeueBehindTheGuards(t *testing.T) {
	t.Helper()
	mustExec(t, f.db, `
		UPDATE withdrawals
		   SET status = 'queued', next_attempt_at = clock_timestamp(),
		       lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL,
		       updated_at = clock_timestamp()
		 WHERE id = ?`, f.withdrawalID)
}

// TestTheDatabaseRefusesASecondLiveSolanaIntent.
//
// Two signings are two independently includable transactions and nothing on
// Solana refuses the second, so this refusal is the only one there is.
func TestTheDatabaseRefusesASecondLiveSolanaIntent(t *testing.T) {
	f := newFixture(t)
	f.held(t, 100_000, 100_100)
	f.requeueBehindTheGuards(t)

	execution := f.claim(t)
	_, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(100_050, 100_150))
	assertPostgresRefusal(t, err, "55000", "whose blockhash is still valid")
}

// TestTheDatabaseRefusesASecondIntentAfterOneLanded.
//
// A closed window is not permission to sign again. It proves only that the
// transaction can never be included FROM NOW ON, and an intent that already
// landed has been paid — so the expiry arm alone would admit this second
// signing, and it pays the customer twice.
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

// TestSolanaSettlesAnAcceptedSend.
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
	f.observeVerdict(t, txHash, feeLamports, true)
}

// observeFailedInclusion is the same block, the same fee, and the opposite
// verdict: a Solana transaction that was included and whose instructions were
// then rolled back. The fee effect is still written because the fee was still
// burned — that is the entire difference between this and a transaction that
// never landed.
func (f *fixture) observeFailedInclusion(t *testing.T, txHash string, feeLamports int64) {
	t.Helper()
	f.observeVerdict(t, txHash, feeLamports, false)
}

func (f *fixture) observeVerdict(
	t *testing.T, txHash string, feeLamports int64, succeeded bool,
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

	// Solana DOES attribute its fee to the payer, so migration 45 keeps the
	// exact-effect proof for this family — unlike Bitcoin, where no address pays
	// the fee, and XRPL, where a successful payment folds it into the sender's
	// balance delta. The fixture has to produce what the chain produces.
	eventID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, 11, ?, ?, ?, ?, 'solana_transaction_fee', 'node', 'canonical',
			'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, blockID, blockHash, txID,
		"solana:"+txHash+":fee", txHash)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, (-?::numeric), ?, 'fee')`,
		uuid.New(), f.blockchainID, eventID, "payer:"+sourcePubkey,
		f.nativeAssetID, sourcePubkey, feeDisplay,
		"-"+strconv.FormatInt(feeLamports, 10))
}

// TestALandedTransactionIsNotAdoptedFromUnderALiveSender. Adoption asks "has
// anyone stopped working on this row", and a send that has not answered yet
// means nobody has. Taking the row then does not lose money — the worker's own
// write simply fails — but it turns an ordinary in-flight send into a state
// conflict nobody can explain from the logs.
func TestALandedTransactionIsNotAdoptedFromUnderALiveSender(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(100_000, 100_100))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// No Broadcast call: the attempt stays 'started', which is exactly what a
	// worker waiting on a send looks like. The transaction has nonetheless
	// landed, so every other adoption condition is satisfied.
	f.observeInclusion(t, prepared.TxHash, prepared.FeeLamports)

	if err := f.store.AdoptLanded(
		context.Background(), []uuid.UUID{f.blockchainID}); !errors.Is(err, ErrStillLive) {
		t.Fatalf("adoption under a live sender = %v, want ErrStillLive", err)
	}
	if got := f.status(t); got != "signing" {
		t.Fatalf("withdrawal is %s, want it left with its sender", got)
	}
}
