package xrploutbound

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

// Real-shaped XRPL classic addresses. They are base58 and CASE SIGNIFICANT,
// which is why nothing in this lane folds them.
const (
	treasuryAddress    = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	destinationAddress = "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe"
)

// fakeSigner returns a deterministic blob and hash. The real signer is xrpl-go's
// wallet; what this lane owns is which FIELDS get signed, and those are asserted
// directly against the payment map.
type fakeSigner struct {
	address string
	seen    map[string]any
	seq     int
}

func (s *fakeSigner) Address() string { return s.address }

func (s *fakeSigner) Sign(payment map[string]any) (string, string, error) {
	s.seen = payment
	s.seq++
	// A distinct hash per signing, in rippled's UPPERCASE bare hex.
	hash := strings.ToUpper(fmt.Sprintf("%064x", s.seq))
	return fmt.Sprintf("120000%02x", s.seq), hash, nil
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
		VALUES (?, ?, 'XRP', 'XRP', true)`, coinID, "xrp-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'XRPL', 'XRP', ?, true)`, chainID, "xrpl-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'XRPL outbound test', 'XRP', 'testnet')`, blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "xrpl", Reference: "1",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "xrpl outbound test", VerificationSource: "test",
	}}, "xrpl-outbound-test"); err != nil {
		t.Fatalf("provision the canonical XRPL configuration: %v", err)
	}
	mustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'xrpl', 144, ?, 'm/44h/144h/0h/0/0', now(), 'test', 'fixture')`,
		blockchainID, treasuryAddress)

	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}

	f := &fixture{
		db: db, blockchainID: blockchainID, assetID: assetID,
		signer: &fakeSigner{address: treasuryAddress},
	}
	f.seedCheckpoint(t)
	f.seedAccount(t)
	f.withdrawalID = f.seedWithdrawal(t)
	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("build the store: %v", err)
	}
	f.store = store
	return f
}

// seedCheckpoint satisfies migration 31's spend gate: a withdrawal reservation is
// refused unless the network has exactly one healthy canonical checkpoint.
func (f *fixture) seedCheckpoint(t *testing.T) {
	t.Helper()
	hash := "0x" + strings.Repeat("1", 64)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 0, ?, NULL, now(), 'canonical', 'confirmed', now(), now())`,
		blockID, f.blockchainID, hash)
	mustExec(t, f.db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash,
			allowlist_revision, version, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:xrpl:canonical:v1', 1, ?, ?, 1, 1, 0, ?,
			now(), now(), false, 0, now(), now())`,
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
		) VALUES (?, ?, ?, ?, ?, 'credit', 1000::numeric, '1000', 'adjustment',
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
			destination_tag, fee_policy, status, max_attempts, next_attempt_at,
			requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'treasury', 12.5, '12.5', 'address', ?,
			42, 'normal', 'queued', 10, now(), 'xrpl-test', now(), now())`,
		id, defaultProjectID, f.blockchainID, f.assetID, destinationAddress)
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

func (f *fixture) request(sequence, ledger uint32) SigningRequest {
	return SigningRequest{
		Account:      AccountState{Sequence: sequence, ValidatedLedger: ledger},
		LedgerWindow: 20, FeeDrops: 12, ProviderID: "rippled",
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

// TestAnXRPLWithdrawalSignsWithTheFieldsItChose.
//
// The lane builds the payment field by field instead of autofilling, precisely so
// the window is bounded and every signed value is recorded. If it autofilled, the
// SDK would pick a sequence and a LastLedgerSequence this system never saw, and
// the recovery decision later would be made against a guess.
func TestAnXRPLWithdrawalSignsWithTheFieldsItChose(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	if execution.AmountDrops != 12_500_000 {
		t.Fatalf("amount = %d drops, want 12500000", execution.AmountDrops)
	}
	if execution.DestinationTag == nil || *execution.DestinationTag != 42 {
		t.Fatalf("destination tag = %v, want 42 — dropping it loses the payment "+
			"inside a hosted wallet", execution.DestinationTag)
	}

	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if prepared.AccountSequence != 7 || prepared.LastLedgerSequence != 1020 {
		t.Fatalf("signed sequence %d window-end %d, want 7 and 1020",
			prepared.AccountSequence, prepared.LastLedgerSequence)
	}
	// Drops go on the wire as STRINGS: a JSON number is a float in most decoders
	// and XRP's total supply in drops exceeds float64's exact integer range.
	if got, ok := f.signer.seen["Amount"].(string); !ok || got != "12500000" {
		t.Fatalf("Amount was signed as %#v, want the string \"12500000\"", f.signer.seen["Amount"])
	}
	if got := f.signer.seen["DestinationTag"]; got != uint32(42) {
		t.Fatalf("DestinationTag was signed as %#v, want 42", got)
	}
	if f.signer.seen["Account"] != treasuryAddress {
		t.Fatalf("signed Account = %v", f.signer.seen["Account"])
	}
	// rippled answers in uppercase bare hex; this deployment stores 0x lowercase.
	if !strings.HasPrefix(prepared.TxHash, "0x") ||
		prepared.TxHash != strings.ToLower(prepared.TxHash) {
		t.Fatalf("tx hash %q is not 0x-prefixed lowercase", prepared.TxHash)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM xrpl_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "1" {
		t.Fatalf("xrpl intents = %s, want 1", got)
	}
}

// TestARejectedSendRequeuesForTheSameSequence.
//
// A rejection is the one answer that establishes something: the transaction can
// never apply as written and nothing consumed the sequence. So it requeues
// immediately — no park, no waiting for a window — and the retry re-reads the
// same sequence, which migration 44 admits because the two are mutually
// exclusive on chain. An unanswered submit establishes none of that and parks
// instead; see TestAnAmbiguousSendParksInsteadOfRequeueing.
func TestARejectedSendRequeuesForTheSameSequence(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	outcome, err := f.store.Broadcast(context.Background(), prepared, time.Second,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("temMALFORMED")
		})
	if err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if outcome != SendRejected {
		t.Fatalf("outcome = %s", outcome)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued" {
		t.Fatalf("withdrawal is %s, want requeued", got)
	}

	// The retry re-reads the same sequence, because the first was never included.
	mustExec(t, f.db, `
		UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
		f.withdrawalID)
	retry := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), retry.Lease, f.signer, f.request(7, 1005)); err != nil {
		t.Fatalf("re-signing at the same sequence must be allowed: %v", err)
	}
}

// TestADifferentSequenceIsRefusedWhileTheOldWindowIsOpen is the protection that
// makes the requeue-immediately design safe.
//
// If the first transaction DID land, account_info returns a higher sequence and
// the retry would carry a different one — two independently includable
// transactions for one obligation. Migration 44 refuses that until the old
// window has closed, so the worker never has to reason about it.
func TestADifferentSequenceIsRefusedWhileTheOldWindowIsOpen(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000)); err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	mustExec(t, f.db, `
		UPDATE withdrawals SET status = 'queued', next_attempt_at = clock_timestamp(),
		    lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL
		 WHERE id = ?`, f.withdrawalID)

	retry := f.claim(t)
	// Ledger 1010 is inside the first intent's window, which closes at 1020.
	_, err := f.store.PrepareSignedTransaction(
		context.Background(), retry.Lease, f.signer, f.request(8, 1010))
	if err == nil {
		t.Fatal("a second sequence was accepted while the first could still be included")
	}
	if !strings.Contains(err.Error(), "still open") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
}

// TestXRPLSettlesWithoutAFeeEffect.
//
// XRPL emits no fee EFFECT on a successful payment — the sender's delta is
// amount+fee as a single balance change, and a lone fee effect appears only on a
// tec-class failure. Migration 45 is what allows settlement to proceed on that
// basis, using the fee the scanner recorded as the whole proof.
func TestXRPLSettlesWithoutAFeeEffect(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000))
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, time.Second,
		func(context.Context, string) (SendOutcome, string, error) {
			return SendAccepted, "rippled-1", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	f.observeInclusion(t, prepared.TxHash, prepared.FeeDrops)

	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "0" {
		t.Fatalf("active holds = %s after settlement, want none", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM project_asset_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("settlement postings = %s, want principal and network fee", got)
	}
}

// observeInclusion ingests the confirmed transaction, with NO fee effect — which
// is what XRPL actually produces on a successful payment.
func (f *fixture) observeInclusion(t *testing.T, txHash string, feeDrops int64) {
	t.Helper()
	f.observeOutcome(t, txHash, feeDrops, true)
}

// observeOutcome is observeInclusion with the RESULT left open. succeeded=false
// is a tec-class result: validated into a ledger, the fee burned, the sequence
// consumed, and no XRP moved.
func (f *fixture) observeOutcome(
	t *testing.T, txHash string, feeDrops int64, succeeded bool,
) {
	t.Helper()
	blockHash := "0x" + strings.Repeat("7a", 32)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 7, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, blockHash, "0x"+strings.Repeat("7b", 32))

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
	feeDisplay := decimal.NewFromInt(feeDrops).Shift(-xrpDecimals).String()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 7, ?, 'confirmed', ?, ?, ?::numeric, ?,
			?, ?, 'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		uuid.New(), f.blockchainID, txHash, blockID, blockHash, succeeded, treasuryAddress,
		feeDisplay, strconv.FormatInt(feeDrops, 10), policyID, version, required, required)
}

// TestADifferentSequenceIsRefusedUntilThisDeploymentHasRead PAST the window.
//
// The window test used to be `previous.last_ledger_sequence >= signed_at_ledger`
// — a comparison against a ledger index the WORKER read from a node. A
// load-balanced rippled pool can answer from a node ahead of the one that
// accepted the first submit, so the worker can believe the window closed while
// this deployment's own scanner has not read those ledgers yet, and the landed
// transaction is therefore not in chain_transactions either. Both halves of the
// old rule pass and a second sequence is admitted: a double pay.
//
// The rule now asks the question only this deployment can answer honestly —
// have WE ingested past it — which is the same proof the recovery loop uses.
func TestADifferentSequenceIsRefusedUntilThisDeploymentHasReadPastTheWindow(t *testing.T) {
	f := newFixture(t)
	execution := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request(7, 1000)); err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	mustExec(t, f.db, `
		UPDATE withdrawals SET status = 'queued', next_attempt_at = clock_timestamp(),
		    lease_owner = NULL, lease_acquired_at = NULL, lease_expires_at = NULL
		 WHERE id = ?`, f.withdrawalID)

	retry := f.claim(t)
	// The node claims ledger 1030 — past the first intent's window, which closes
	// at 1020 — while the canonical checkpoint has read nothing near it.
	_, err := f.store.PrepareSignedTransaction(
		context.Background(), retry.Lease, f.signer, f.request(8, 1030))
	if err == nil {
		t.Fatal("a second sequence was admitted on a node's word alone")
	}
	if !strings.Contains(err.Error(), "still open as far as this deployment has ingested") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
}
