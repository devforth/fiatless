package solanaoutbound

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/mr-tron/base58"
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
	return "AQABAg==", base58.Encode(raw), nil
}

type fixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
	store        *Store
	signer       *fakeSigner
}

func newFixture(t *testing.T) *fixture {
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
		db: db, blockchainID: blockchainID, assetID: assetID,
		signer: &fakeSigner{address: sourcePubkey},
	}
	f.seedCheckpoint(t, true)
	f.seedAccount(t)
	f.withdrawalID = f.seedWithdrawal(t)
	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("build the store: %v", err)
	}
	f.store = store
	return f
}

// seedCheckpoint writes the canonical checkpoint. `fresh` controls whether the
// scanner looks alive, which RecoverExpired depends on.
func (f *fixture) seedCheckpoint(t *testing.T, fresh bool) {
	t.Helper()
	hash := "0x" + strings.Repeat("1", 64)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 0, ?, NULL, now(), 'canonical', 'confirmed', now(), now())`,
		blockID, f.blockchainID, hash)
	scannedAt := "clock_timestamp()"
	if !fresh {
		scannedAt = "clock_timestamp() - interval '1 hour'"
	}
	mustExec(t, f.db, fmt.Sprintf(`
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash,
			allowlist_revision, version, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:solana:canonical:v1', 1, ?, ?, 1, 1, 0, ?,
			now(), %s, false, 0, now(), now())`, scannedAt),
		uuid.New(), f.blockchainID, blockID, hash, hash)
}

func (f *fixture) seedAccount(t *testing.T) {
	t.Helper()
	accountID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'active', now(), now())`,
		accountID, defaultProjectID, f.blockchainID, f.assetID)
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
		) VALUES (?, ?, ?, ?, ?, 'credit', 100::numeric, '100', 'adjustment',
			'operator_adjustment', ?, 'operator@example.test', now())`,
		uuid.New(), accountID, defaultProjectID, f.blockchainID, f.assetID, auditID)
}

func (f *fixture) seedWithdrawal(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at, requested_by,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'treasury', 2.5, '2.5', 'address', ?,
			'normal', 'queued', 10, now(), 'solana-test', now(), now())`,
		id, defaultProjectID, f.blockchainID, f.assetID, destinationPubkey)
	return id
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
	if execution.AmountLamports != 2_500_000_000 {
		t.Fatalf("amount = %d lamports, want 2500000000", execution.AmountLamports)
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

// TestRecoveryWaitsForTheBlockhashToAgeOut.
func TestRecoveryWaitsForTheBlockhashToAgeOut(t *testing.T) {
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

	// Still inside the window: nothing may be concluded.
	err = f.store.RecoverExpired(
		context.Background(), "recovery", []uuid.UUID{f.blockchainID}, 100_050, time.Second)
	if !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery acted while the blockhash was still valid: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "signing" {
		t.Fatalf("withdrawal is %s, want still signing", got)
	}

	// Past the window: the transaction can never be included by anyone.
	if err := f.store.RecoverExpired(
		context.Background(), "recovery", []uuid.UUID{f.blockchainID},
		100_101, time.Second); err != nil {
		t.Fatalf("recovery after the blockhash aged out: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued" {
		t.Fatalf("withdrawal is %s after recovery, want queued", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "0" {
		t.Fatalf("active holds = %s after recovery, want none released", got)
	}
}

// TestRecoveryRefusesWhenTheScannerIsNotLooking is the subtle half of the proof.
//
// "No chain transaction carries this hash" is only evidence if the scanner has
// HAD THE CHANCE to record one. A lagging or halted scanner is silent for exactly
// the same reason an absent transaction is, and treating that silence as proof
// would release the holds on a payment that actually landed — then sign a second
// one once the window closed.
func TestRecoveryRefusesWhenTheScannerIsNotLooking(t *testing.T) {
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
	// The scanner has not reported in an hour.
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET last_successful_scan_at = clock_timestamp() - interval '1 hour'
		 WHERE blockchain_id = ?`, f.blockchainID)

	// The blockhash HAS aged out, so the only thing holding recovery back is the
	// scanner's silence being unusable as evidence.
	err = f.store.RecoverExpired(
		context.Background(), "recovery", []uuid.UUID{f.blockchainID}, 100_101, time.Second)
	if !errors.Is(err, ErrStillLive) {
		t.Fatalf("recovery trusted a stale scanner's silence: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "signing" {
		t.Fatalf("withdrawal is %s, want held until the scanner catches up", got)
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
		) VALUES (?, ?, ?, ?, 11, ?, 'confirmed', true, ?, ?::numeric, ?,
			?, ?, 'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, blockID, blockHash, sourcePubkey,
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
		f.assetID, sourcePubkey, feeDisplay,
		"-"+strconv.FormatInt(feeLamports, 10))
}
