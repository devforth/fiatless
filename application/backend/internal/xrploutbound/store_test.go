package xrploutbound

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	xrpl_wallet "github.com/Peersyst/xrpl-go/xrpl/wallet"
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

// Real-shaped classic addresses; case significant. The treasury is the genesis account, whose key is public.
const (
	treasuryAddress    = "rHb9CJAWyB4rj91VRWn96DkukG4bwdtyTh"
	treasurySeed       = "snoPBrXtMeMyMHUVTgbuqAfg1SUTb"
	destinationAddress = "rPT1Sjq2YGrBMTttX4GZHjKu9dyfzbpAYe"
)

// Signs for real: the lane decodes the bytes, so an invented blob would be refused.
type fakeSigner struct {
	address string
	seen    map[string]any
	seq     int
}

func (s *fakeSigner) Address() string { return s.address }

func (s *fakeSigner) Sign(payment map[string]any) (string, string, error) {
	s.seen = payment
	s.seq++
	treasury, err := xrpl_wallet.FromSeed(treasurySeed, "")
	if err != nil {
		return "", "", err
	}
	return treasury.Sign(payment)
}

// An honest node that applied none of the sends a test signs: no sequence of theirs is used, every window closed.
// It knows the treasury alone, which every payout's sends leave.
func untouchedTreasury(_ context.Context, address string) (AccountState, error) {
	if address != treasuryAddress {
		return AccountState{}, fmt.Errorf("asked for %s, not the treasury", address)
	}
	return AccountState{Sequence: 1, ValidatedLedger: math.MaxUint32, BalanceDrops: 1_000_000_000}, nil
}

type fixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
	store        *Store
	signer       *fakeSigner
	// What a payout's success credits its destination: the whole amount when empty.
	credited string
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'XRP', 'XRP')`, coinID, "xrp-"+suffix)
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
	// The ledger's 1000 XRP above the reserve, read an hour ago: a worker's cycle still reads its own.
	mustExec(t, db, `
		INSERT INTO xrpl_account_reserves (blockchain_id, account_address, xrp_balance_drops, owner_count,
			reserve_base_drops, reserve_increment_drops, observed_ledger, observed_at)
		VALUES (?, ?, 1010000000, 0, ?, 2000000, 1, now() - interval '1 hour')`,
		blockchainID, treasuryAddress, reserveBaseDrops)
	return f
}

// The spend gate refuses a reservation unless the network has one healthy canonical checkpoint. It has read ledger
// 1000, the validated ledger the tests' nodes answer: a signing counts its window from no further than that.
func (f *fixture) seedCheckpoint(t *testing.T) {
	t.Helper()
	hash := strings.Repeat("1", 64)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, 0, ?, repeat('0', 64), now(), 'canonical', now(), now())`,
		blockID, f.blockchainID, hash)
	mustExec(t, f.db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash,
			allowlist_revision, version, observed_position, observed_hash,
			node_heads_observed_at, last_successful_scan_at, scanner_stale,
			scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:xrpl:canonical:v1', 1001, ?, ?, 1, 1, 1000, ?,
			now(), now(), false, 0, now(), now())`,
		uuid.New(), f.blockchainID, blockID, hash, hash)
}

func (f *fixture) seedAccount(t *testing.T) {
	t.Helper()
	accountID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO ledger_accounts (
			id, blockchain_id, chain_asset_id, status, created_at, updated_at
		) VALUES (?, ?, ?, 'active', now(), now())`,
		accountID, f.blockchainID, f.assetID)
	auditID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at
		) VALUES (?, 'admin_user', 'operator@example.test',
			'outbound.balance.adjustment', 'ledger_account', ?,
			'{"safe":true}'::jsonb, now())`,
		auditID, uuid.NewString())
	mustExec(t, f.db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id,
			direction, amount, role, source_type, audit_event_id,
			created_by, effective_at
		) VALUES (?, ?, ?, ?, 'credit', 1000::numeric, 'adjustment',
			'operator_adjustment', ?, 'operator@example.test', now())`,
		uuid.New(), accountID, f.blockchainID, f.assetID, auditID)
}

func (f *fixture) seedWithdrawal(t *testing.T) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			destination_tag, fee_policy, status, max_attempts, next_attempt_at,
			requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, 12.5, 'address', ?,
			42, 'normal', 'queued', 10, now(), 'xrpl-test', now(), now(), gen_random_uuid()::text)`,
		id, f.blockchainID, f.assetID, destinationAddress)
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

func TestAnXRPLWithdrawalSignsWithTheFieldsItChose(t *testing.T) {
	t.Parallel()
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
	if got, ok := f.signer.seen["Amount"].(string); !ok || got != "12500000" {
		t.Fatalf("Amount was signed as %#v, want the string \"12500000\"", f.signer.seen["Amount"])
	}
	if got := f.signer.seen["DestinationTag"]; got != uint32(42) {
		t.Fatalf("DestinationTag was signed as %#v, want 42", got)
	}
	if f.signer.seen["Account"] != treasuryAddress {
		t.Fatalf("signed Account = %v", f.signer.seen["Account"])
	}
	if !chainhash.ValidTransaction(chainhash.XRPL, prepared.TxHash) {
		t.Fatalf("tx hash %q is not rippled's bare uppercase hex", prepared.TxHash)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM signed_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "1" {
		t.Fatalf("xrpl intents = %s, want 1", got)
	}
}

func TestARejectedSendRequeuesForTheSameSequence(t *testing.T) {
	t.Parallel()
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

	mustExec(t, f.db, `
		UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
		f.withdrawalID)
	retry := f.claim(t)
	if _, err := f.store.PrepareSignedTransaction(
		context.Background(), retry.Lease, f.signer, f.request(7, 1005)); err != nil {
		t.Fatalf("re-signing at the same sequence must be allowed: %v", err)
	}
}

// Settlement must not require a fee effect: on success XRPL folds the fee into the sender's delta.
func TestXRPLSettlesWithoutAFeeEffect(t *testing.T) {
	t.Parallel()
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
		SELECT count(*)::text FROM ledger_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("settlement postings = %s, want principal and network fee", got)
	}
}

func (f *fixture) observeInclusion(t *testing.T, txHash string, feeDrops int64) {
	t.Helper()
	f.observeOutcome(t, txHash, feeDrops, true)
}

// succeeded=false is a tec result: validated, fee burned, sequence consumed, nothing moved.
func (f *fixture) observeOutcome(
	t *testing.T, txHash string, feeDrops int64, succeeded bool,
) {
	t.Helper()
	f.observeOutcomeAt(t, txHash, feeDrops, succeeded, 7)
}

func (f *fixture) observeOutcomeAt(
	t *testing.T, txHash string, feeDrops int64, succeeded bool, position int64,
) {
	t.Helper()
	blockHash := strings.Repeat("7A", 28) + fmt.Sprintf("%08X", position)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
		blockID, f.blockchainID, position, blockHash, strings.Repeat("7B", 32))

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
	// As the decoder records a payment: its destination, and the tag it named (null for none).
	var named struct {
		Destination *string `gorm:"column:destination_address"`
		Tag         *int64  `gorm:"column:destination_tag"`
	}
	if err := f.db.Raw(`
		SELECT intent.xrpl_destination_address AS destination_address, withdrawal.destination_tag
		  FROM signed_transaction_intents AS intent
		  JOIN withdrawals AS withdrawal ON withdrawal.id = intent.withdrawal_id
		 WHERE intent.tx_hash = ?`, txHash).Scan(&named).Error; err != nil {
		t.Fatalf("read the signed payment's destination: %v", err)
	}
	metadata, err := json.Marshal(map[string]*int64{"destination_tag": named.Tag})
	if err != nil {
		t.Fatal(err)
	}
	txID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, recipient_address, metadata, fee, raw_fee,
			effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', ?, ?, ?, ?::jsonb, ?::numeric, ?,
			?, ?, ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, blockID, position, blockHash, succeeded, treasuryAddress,
		named.Destination, string(metadata),
		feeDisplay, strconv.FormatInt(feeDrops, 10), policyID, version, required, required)
	// A payout's success moved its amount; another sender's transaction is no payout of ours.
	if succeeded && f.scalar(t, `SELECT count(*) FROM signed_transaction_intents WHERE tx_hash = ?`, txHash) == "1" {
		if f.credited != "" {
			testutil.RecordShortPayoutTransfer(t, f.db, txID, f.credited)
		} else {
			testutil.RecordPayoutTransfer(t, f.db, txID)
		}
	}
}
