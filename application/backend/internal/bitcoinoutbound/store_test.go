package bitcoinoutbound

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/bitcoinutxo"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

var defaultProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

// outboundFixture is a Bitcoin network that can actually sign: a bound treasury
// whose key this test holds, funded coins on it, a healthy canonical checkpoint
// (the withdrawal spend gate refuses without one), and a queued withdrawal.
type outboundFixture struct {
	// depositKeys are the keys behind the deposit addresses the sweep tests fund.
	// The withdrawal lane's signer never sees them.
	depositKeys  map[string]*btcec.PrivateKey
	walletMetaID uuid.UUID

	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	treasury     string
	script       []byte
	signer       *TreasurySigner
	withdrawalID uuid.UUID
	store        *Store
	blockID      uuid.UUID
	chainTxID    uuid.UUID
	// spends counts observed spends, so each one lands in its own block.
	spends int
}

func newOutboundFixture(t *testing.T) *outboundFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	key := testKey(1)
	treasury, script := taprootAddress(t, key)

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Bitcoin', 'BTC', true)`, coinID, "btc-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Bitcoin', 'BTC', ?, true)`, chainID, "bitcoin-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Bitcoin outbound test', 'BTC', 'signet')`, blockchainID, chainID)

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "bip122", Reference: "00000008819873e925422c1f",
		NativeDecimals: 8, RequiredConfirmations: 1,
		ProvisioningReason: "bitcoin outbound test", VerificationSource: "test",
	}}, "bitcoin-outbound-test"); err != nil {
		t.Fatalf("provision the canonical Bitcoin configuration: %v", err)
	}

	// The signer binding is what loadExecution reads as the source address, and
	// PrepareSignedTransaction refuses if the in-process signer disagrees with it.
	mustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at, created_by, change_reason
		) VALUES (?, 'local', 'bip86', 1, ?, 'm/86h/1h/0h/0/0', now(), 'test', 'fixture')`,
		blockchainID, treasury)

	var assetID uuid.UUID
	if err := db.Raw(`
		SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'
	`, blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("load the native asset: %v", err)
	}

	f := &outboundFixture{
		db: db, blockchainID: blockchainID, assetID: assetID,
		treasury: treasury, script: script,
		signer: testSigner(t, key, treasury),
	}
	f.seedCheckpoint(t)
	f.seedAccount(t)
	f.blockID, f.chainTxID = f.seedProvenance(t)
	f.withdrawalID = f.seedWithdrawal(t, "0.005")

	store, err := NewStore(db)
	if err != nil {
		t.Fatalf("build the outbound store: %v", err)
	}
	f.store = store
	return f
}

// seedCheckpoint satisfies migration 31's spend gate: a withdrawal reservation is
// refused unless the network has exactly one healthy canonical checkpoint. Without
// it the lane would sign against a chain nothing is scanning.
func (f *outboundFixture) seedCheckpoint(t *testing.T) {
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
		) VALUES (?, ?, 'live:bitcoin:canonical:v1', 1, ?, ?, 1, 1, 0, ?,
			now(), now(), false, 0, now(), now())`,
		uuid.New(), f.blockchainID, blockID, hash, hash)
}

// seedAccount opens the project's asset account and credits it, because a
// withdrawal reservation is checked against spendable balance.
func (f *outboundFixture) seedAccount(t *testing.T) {
	t.Helper()
	accountID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, created_at, updated_at
		) VALUES (?, ?, ?, ?, 'active', now(), now())`,
		accountID, defaultProjectID, f.blockchainID, f.assetID)
	// An operator adjustment needs its audit event: the posting table will not
	// accept money appearing with no recorded reason.
	auditID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO audit_events (
			id, project_id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at
		) VALUES (?, ?, 'admin_user', 'operator@example.test',
			'outbound.balance.adjustment', 'project_asset_account', ?,
			'{"safe":true}'::jsonb, now())`,
		auditID, defaultProjectID, uuid.NewString())
	// raw_amount = amount::text is a CHECK, so the two spellings must match
	// exactly rather than merely denote the same quantity.
	mustExec(t, f.db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at
		) VALUES (?, ?, ?, ?, ?, 'credit', 1::numeric, '1', 'adjustment',
			'operator_adjustment', ?, 'operator@example.test', now())`,
		uuid.New(), accountID, defaultProjectID, f.blockchainID, f.assetID, auditID)
}

// seedProvenance creates the block and transaction a coin must point at. The
// provenance columns on bitcoin_utxos are NOT NULL so a coin cannot exist without
// saying where it came from.
func (f *outboundFixture) seedProvenance(t *testing.T) (uuid.UUID, uuid.UUID) {
	t.Helper()
	blockHash := "0x" + strings.Repeat("22", 32)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 5, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, blockHash, "0x"+strings.Repeat("33", 32))

	var policyID uuid.UUID
	if err := f.db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, f.blockchainID).Row().Scan(&policyID); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}
	chainTxID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 5, ?, 'confirmed', ?, 1, 'count', 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		chainTxID, f.blockchainID, "0x"+strings.Repeat("44", 32), blockID, blockHash, policyID)
	return blockID, chainTxID
}

// fund adds one spendable coin on the treasury.
func (f *outboundFixture) fund(t *testing.T, txid string, vout int, sats int64) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO bitcoin_utxos (
			id, blockchain_id, txid, vout, address, script_pubkey, amount_sat,
			observed_block_id, observed_position, chain_transaction_id, status
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 5, ?, 'available')`,
		id, f.blockchainID, txid, vout, f.treasury, f.script, sats,
		f.blockID, f.chainTxID)
	return id
}

func (f *outboundFixture) seedWithdrawal(t *testing.T, amount string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	// A real signet P2TR destination, because the signer derives its script.
	destination, _ := taprootAddress(t, testKey(7))
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at, requested_by,
			created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'treasury', ?::numeric, ?, 'address', ?,
			'normal', 'queued', 10, now(), 'outbound-test', now(), now())`,
		id, defaultProjectID, f.blockchainID, f.assetID, amount, amount, destination)
	return id
}

func (f *outboundFixture) claim(t *testing.T) *Execution {
	t.Helper()
	execution, err := f.store.Claim(
		context.Background(), "worker-1", []uuid.UUID{f.blockchainID}, 5*time.Minute)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	return execution
}

func (f *outboundFixture) request() SigningRequest {
	return SigningRequest{
		FeeRateSatPerVByte: 10, CoinLeaseDuration: 10 * time.Minute,
		ProviderID: "bitcoin-core",
	}
}

func (f *outboundFixture) scalar(t *testing.T, query string, args ...any) string {
	t.Helper()
	var value string
	if err := f.db.Raw(query, args...).Row().Scan(&value); err != nil {
		t.Fatalf("scalar %q: %v", strings.Fields(query)[0], err)
	}
	return value
}

func mustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %q: %v", strings.Fields(query)[0], err)
	}
}

// TestABitcoinWithdrawalSignsAndBroadcasts is the whole lane: claim, reserve,
// sign against the real key, persist the intent pair, send, settle the attempt.
func TestABitcoinWithdrawalSignsAndBroadcasts(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	execution := f.claim(t)
	if execution.AmountSat != 500_000 {
		t.Fatalf("principal = %d sat, want 500000", execution.AmountSat)
	}
	if execution.SourceAddress != f.treasury {
		t.Fatalf("source = %q, want the bound treasury %q", execution.SourceAddress, f.treasury)
	}

	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if len(prepared.SignedTransactionBytes()) == 0 {
		t.Fatal("no signed bytes were persisted")
	}

	// The intent pair must exist and agree with the reservation — migration 42's
	// trigger checks the second against the first.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM bitcoin_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "1" {
		t.Fatalf("bitcoin intents = %s, want 1", got)
	}
	if got := f.scalar(t, `
		SELECT txid FROM bitcoin_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != prepared.TxID {
		t.Fatalf("intent txid %s does not match the signed transaction %s", got, prepared.TxID)
	}
	// Both ledger holds, principal and network fee, against the same asset.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("active ledger holds = %s, want principal and network fee", got)
	}
	// The coin is held, not merely selected.
	if got := f.scalar(t, `
		SELECT status FROM bitcoin_utxos WHERE blockchain_id = ?
	`, f.blockchainID); got != "reserved" {
		t.Fatalf("coin is %s, want reserved", got)
	}

	outcome, err := f.store.Broadcast(context.Background(), prepared, time.Minute,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAccepted, "node-1", nil
		})
	if err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if outcome != SendAccepted {
		t.Fatalf("outcome = %s", outcome)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want broadcast", got)
	}
	if got := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`, f.withdrawalID); got != prepared.TxID {
		t.Fatalf("withdrawal carries %s, want the signed txid %s", got, prepared.TxID)
	}
}

// TestARejectedSendRequeuesAndKeepsTheCoins is Bitcoin's distinctive recovery.
//
// The coins stay reserved — migration 42 refuses to release a signed reservation
// — and the withdrawal returns to queued. That is safe here and nowhere else: the
// retry spends the same outpoints, so the chain permits at most one of the two
// transactions to confirm.
func TestARejectedSendRequeuesAndKeepsTheCoins(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	outcome, err := f.store.Broadcast(context.Background(), prepared, time.Minute,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("min relay fee not met")
		})
	if err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if outcome != SendRejected {
		t.Fatalf("outcome = %s, want rejected", outcome)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "queued" {
		t.Fatalf("withdrawal is %s, want requeued", got)
	}
	// THE POINT: the coins are still held.
	if got := f.scalar(t, `
		SELECT status FROM bitcoin_utxos WHERE blockchain_id = ?
	`, f.blockchainID); got != "reserved" {
		t.Fatalf("coin is %s after a rejection, want still reserved", got)
	}
}

// TestARetrySpendsTheSameCoins. Reserving a second, disjoint set would produce
// two transactions that could BOTH confirm — the one thing this lane exists to
// prevent. A fee bump must therefore reuse the existing hold.
func TestARetrySpendsTheSameCoins(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	// A second coin. Which one the selector prefers is its business — what
	// matters is that the retry does not get to choose again.
	f.fund(t, "0x"+strings.Repeat("5a", 32), 0, 5_000_000)

	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	firstCoins := f.reservedOutpoints(t, prepared.CoinReservationID)
	if firstCoins == "" {
		t.Fatal("the first attempt reserved no coins")
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendRejected, "", errors.New("rejected")
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}

	// Re-claim and re-sign at a higher fee rate.
	retry := f.claim(t)
	bumped := f.request()
	bumped.FeeRateSatPerVByte = 40
	second, err := f.store.PrepareSignedTransaction(
		context.Background(), retry.Lease, f.signer, bumped)
	if err != nil {
		t.Fatalf("retry prepare: %v", err)
	}
	if second.CoinReservationID != prepared.CoinReservationID {
		t.Fatal("the retry took a new reservation instead of reusing the held coins")
	}
	// The same OUTPOINTS, not merely the same reservation row. This is the
	// property the chain relies on to make the two transactions exclusive.
	if firstCoins != f.reservedOutpoints(t, second.CoinReservationID) {
		t.Fatalf("the retry spends %s, the first attempt spent %s",
			f.reservedOutpoints(t, second.CoinReservationID), firstCoins)
	}
	if second.TxID == prepared.TxID {
		t.Fatal("a fee bump must produce a different transaction")
	}
	if second.FeeSat <= prepared.FeeSat {
		t.Fatalf("bumped fee %d is not above the original %d", second.FeeSat, prepared.FeeSat)
	}
}

// reservedOutpoints is the coin set a reservation holds, as a stable string.
func (f *outboundFixture) reservedOutpoints(t *testing.T, reservationID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT COALESCE(string_agg(txid || ':' || vout, ',' ORDER BY txid, vout), '')
		  FROM bitcoin_utxos WHERE reserved_by_reservation_id = ?
	`, reservationID)
}

// TestAnUnknownSendAlsoRequeues. An ambiguous outcome might be propagating right
// now, and on every other chain that forces a reconciliation lane. Here it does
// not: the retry conflicts with it by construction.
func TestAnUnknownSendAlsoRequeues(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	outcome, err := f.store.Broadcast(context.Background(), prepared, time.Minute,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAmbiguous, "", fmt.Errorf("connection reset")
		})
	if err != nil {
		t.Fatalf("broadcast: %v", err)
	}
	if outcome != SendAmbiguous {
		t.Fatalf("outcome = %s, want ambiguous", outcome)
	}
	if got := f.scalar(t, `
		SELECT safe_error_code FROM outbound_broadcast_attempts WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "send_outcome_unknown" {
		t.Fatalf("attempt recorded %q, want send_outcome_unknown", got)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "queued" {
		t.Fatalf("withdrawal is %s, want requeued", got)
	}
}

// TestACrashAfterSendingIsRecovered is the window Broadcast leaves open on
// purpose: the send happens before its outcome is written, so a process that
// dies in between leaves the withdrawal in `signing` under a lease nobody holds,
// its attempt still `started`, and its bytes possibly propagating.
//
// Every ordinary path is closed to that row — the claim matches `queued` only —
// so before the recovery existed it stayed there forever.
func TestACrashAfterSendingIsRecovered(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	// Long enough to sign under, short enough to lapse inside a test. It cannot
	// be shortened afterwards: migration 8 refuses a signing lease whose expiry
	// decreases, which is the very fence this recovery has to respect.
	execution, err := f.store.Claim(context.Background(), "worker-that-dies",
		[]uuid.UUID{f.blockchainID}, 5*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	// The crash is the absence of a Broadcast call.
	f.awaitLapsedLease(t)

	// A withdrawal that reached an intent is NOT requeued for a fresh signing.
	// The new generation would have to sign new bytes — migration 12 binds an
	// attempt to its intent's fence — and the old bytes would still be out there.
	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, 5*time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("a signed withdrawal was requeued for re-signing: %v", err)
	}

	// Through the worker, because a recovery nothing calls looks exactly like a
	// lane with nothing to recover.
	node := &captureNode{}
	if err := f.worker(t, node, &stubFees{rate: 10}).
		ProcessNext(context.Background()); err != nil {
		t.Fatalf("recover the stranded send: %v", err)
	}
	// THE POINT: the same bytes, not a re-signing. A second signing over these
	// coins would be a second transaction the network could hold at once.
	if !bytes.Equal(node.wire, prepared.SignedTransactionBytes()) {
		t.Fatal("the recovery sent bytes other than the ones that were signed")
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s after recovery, want broadcast", got)
	}
	if got := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != prepared.TxID {
		t.Fatalf("withdrawal records %s, want the signed %s", got, prepared.TxID)
	}
	if got := f.scalar(t, `
		SELECT status FROM outbound_broadcast_attempts WHERE id = ?
	`, prepared.BroadcastAttemptID); got != "accepted" {
		t.Fatalf("the stranded attempt is %s, want accepted", got)
	}
}

// TestACrashBeforeSigningIsRequeued is the other half of the same window. Claim
// moves a withdrawal to `signing` in its own transaction, so a worker that dies
// before it signs leaves a row with no intent and no held coins — safe to sign
// from scratch, and unreachable until something requeues it.
func TestACrashBeforeSigningIsRequeued(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	execution, err := f.store.Claim(context.Background(), "worker-that-dies",
		[]uuid.UUID{f.blockchainID}, 2*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	f.awaitLapsedLease(t)

	retry, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, 5*time.Minute)
	if err != nil {
		t.Fatalf("the stranded withdrawal was never requeued: %v", err)
	}
	if retry.Lease.WithdrawalID != f.withdrawalID {
		t.Fatalf("claimed %s, want the stranded %s",
			retry.Lease.WithdrawalID, f.withdrawalID)
	}
	// A fenced claim like any other: the dead worker's writes can no longer land.
	if retry.Lease.FencingToken <= execution.Lease.FencingToken {
		t.Fatalf("recovered fence %d does not exceed the dead worker's %d",
			retry.Lease.FencingToken, execution.Lease.FencingToken)
	}
	if got := f.scalar(t, `SELECT last_error FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "signing_lease_expired" {
		t.Fatalf("recorded reason %q, want signing_lease_expired", got)
	}
}

// TestALiveSigningLeaseIsNotStolen. An expired lease is what proves a worker
// stopped; a live one proves nothing, and a second worker acting beside the
// first would either sign a second transaction over one reservation or resend
// bytes whose outcome the first is still waiting for.
//
// Both recoveries are run against both states on purpose. Before an intent
// exists only the requeue can reach the row, after one exists only the resend
// can, and they are separate predicates over the same lease — a test that
// exercised one state would leave the other's expiry check unproven.
func TestALiveSigningLeaseIsNotStolen(t *testing.T) {
	for name, signed := range map[string]bool{
		"before signing": false,
		"after signing":  true,
	} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

			execution := f.claim(t)
			if signed {
				if _, err := f.store.PrepareSignedTransaction(
					context.Background(), execution.Lease, f.signer, f.request()); err != nil {
					t.Fatalf("prepare: %v", err)
				}
			}

			if _, err := f.store.RecoverStrandedSend(context.Background(),
				[]uuid.UUID{f.blockchainID}, time.Minute,
				func(context.Context, []byte) (SendOutcome, string, error) {
					t.Error("a live send was re-sent underneath its own worker")
					return SendAccepted, "", nil
				}); !errors.Is(err, ErrNoWork) {
				t.Fatalf("a live send was recovered: %v", err)
			}
			if _, err := f.store.Claim(context.Background(), "worker-2",
				[]uuid.UUID{f.blockchainID}, 5*time.Minute); !errors.Is(err, ErrNoWork) {
				t.Fatalf("a live signing lease was claimable: %v", err)
			}

			if got := f.scalar(t, `SELECT lease_owner FROM withdrawals WHERE id = ?`,
				f.withdrawalID); got != "worker-1" {
				t.Fatalf("lease owner is %q, want the original worker-1", got)
			}
			if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
				f.withdrawalID); got != "signing" {
				t.Fatalf("withdrawal is %s under a live lease, want still signing", got)
			}
			if got := f.scalar(t, `SELECT lease_fencing_token::text FROM withdrawals WHERE id = ?`,
				f.withdrawalID); got != strconv.FormatInt(execution.Lease.FencingToken, 10) {
				t.Fatalf("fence moved to %s under a live lease, want %d",
					got, execution.Lease.FencingToken)
			}
		})
	}
}

// captureNode keeps the exact bytes it was handed, which is what a recovery has
// to be judged on: re-sending anything else would be a second transaction.
type captureNode struct{ wire []byte }

func (n *captureNode) SendRaw(_ context.Context, wire []byte) (SendOutcome, string, error) {
	n.wire = wire
	// What a node answers for a transaction it already holds.
	return SendAccepted, "txn-already-known", nil
}

// awaitLapsedLease waits for the withdrawal's signing lease to expire ON THE
// DATABASE CLOCK. The Go clock is only the timeout: the lease is compared
// against clock_timestamp() everywhere it matters, and a container whose clock
// sits milliseconds away from this process would make the wait flake.
func (f *outboundFixture) awaitLapsedLease(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for time.Now().Before(deadline) {
		if f.scalar(t, `
			SELECT (lease_expires_at <= clock_timestamp())::text
			  FROM withdrawals WHERE id = ?`, f.withdrawalID) == "true" {
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	t.Fatal("the signing lease never lapsed")
}

// TestSignedCoinsCannotBeHandedBack is the guard the whole lane rests on, and it
// is the one that has no counterpart on EVM or Tron.
//
// A signed Bitcoin transaction never expires: its bytes stay valid for as long
// as its inputs are unspent. So releasing the reservation would return coins a
// live transaction may still spend to the selectable set, where a second
// withdrawal could take them — and if the first transaction then confirmed, the
// second would be invalid forever while its ledger entry said funded.
//
// Reclaim is asserted too, because it is the path a recovery lane would reach
// for: an expired lease proves a worker stopped, never that it stopped before
// broadcasting, so it must not be an escape hatch around this refusal.
func TestSignedCoinsCannotBeHandedBack(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}

	coins, err := bitcoinutxo.NewStore(f.db)
	if err != nil {
		t.Fatalf("build the reservation store: %v", err)
	}
	held, err := coins.Load(context.Background(), prepared.CoinReservationID)
	if err != nil {
		t.Fatalf("load the reservation: %v", err)
	}

	release := bitcoinutxo.ReleaseRequest{
		ReservationID: prepared.CoinReservationID,
		Owner:         held.LeaseOwner, FencingToken: held.FencingToken,
		ReasonCode: "operator_cancelled", ReleasedBy: "operator",
	}
	if err := coins.Release(context.Background(), release); !errors.Is(
		err, bitcoinutxo.ErrReservationSigned) {
		t.Fatalf("releasing signed coins returned %v, want ErrReservationSigned", err)
	}

	// The same refusal must hold for a reclaim of an expired lease, which is what
	// a crash-recovery lane would try.
	mustExec(t, f.db, `
		UPDATE bitcoin_utxo_reservations
		   SET lease_acquired_at = clock_timestamp() - interval '20 minutes',
		       lease_expires_at  = clock_timestamp() - interval '10 minutes'
		 WHERE id = ?`, prepared.CoinReservationID)
	release.Reclaim = true
	if err := coins.Release(context.Background(), release); !errors.Is(
		err, bitcoinutxo.ErrReservationSigned) {
		t.Fatalf("reclaiming signed coins returned %v, want ErrReservationSigned", err)
	}

	// And the refusal rolled the whole thing back: the coins are still held, not
	// merely un-released.
	if got := f.scalar(t, `
		SELECT status FROM bitcoin_utxos WHERE blockchain_id = ?
	`, f.blockchainID); got != "reserved" {
		t.Fatalf("coin is %s after two refused releases, want still reserved", got)
	}
	if got := f.scalar(t, `
		SELECT status FROM bitcoin_utxo_reservations WHERE id = ?
	`, prepared.CoinReservationID); got != "active" {
		t.Fatalf("reservation is %s, want still active", got)
	}
}

// TestSigningRefusesAnUnfundedTreasury. Insufficient funds must be a legible
// refusal the worker can wait on, not a partially written intent.
func TestSigningRefusesAnUnfundedTreasury(t *testing.T) {
	f := newOutboundFixture(t)
	// A coin far too small to cover the payment plus its fee.
	f.fund(t, "0x"+nonPalindromicTxID, 0, 1_000)

	execution := f.claim(t)
	_, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err == nil {
		t.Fatal("an unfunded treasury must be refused")
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM bitcoin_transaction_intents WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "0" {
		t.Fatalf("a failed signing left %s intents behind", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM bitcoin_utxo_reservations WHERE withdrawal_id = ?
	`, f.withdrawalID); got != "0" {
		t.Fatalf("a failed signing left %s coin reservations behind", got)
	}
}

// stubNode and stubFees let the worker run without a node.
type stubNode struct {
	outcome SendOutcome
	err     error
	// calls counts broadcasts, so a test can assert that a lane which decided
	// NOT to send really did not send. Without it "no error" and "nothing
	// happened" look the same.
	calls int
}

func (s *stubNode) SendRaw(context.Context, []byte) (SendOutcome, string, error) {
	s.calls++
	return s.outcome, "", s.err
}

type stubFees struct {
	rate int64
	err  error
}

func (s *stubFees) FeeRate(context.Context) (int64, error) { return s.rate, s.err }

func (f *outboundFixture) worker(t *testing.T, node Node, fees FeeSource) *Worker {
	t.Helper()
	worker, err := NewWorker(f.store, node, fees, f.signer, WorkerConfig{
		Owner: "worker-1", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: 5 * time.Minute, CoinLeaseDuration: 10 * time.Minute,
		RetryDelay: time.Second, ProviderID: "bitcoin-core",
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}
	return worker
}

// TestAFailedSigningReleasesTheClaim.
//
// Claim moves a withdrawal to `signing` in its own transaction, and Claim only
// ever matches `queued`. So before this release existed, every ordinary signing
// failure — a fee estimate outside policy, an unfundable treasury, more coins
// than one transaction may hold — left the withdrawal in a state no worker could
// ever pick up again. Not a race: the common path.
func TestAFailedSigningReleasesTheClaim(t *testing.T) {
	for name, setup := range map[string]struct {
		fees  *stubFees
		funds int64
	}{
		"no usable fee estimate":  {fees: &stubFees{err: errors.New("no estimate")}, funds: 900_000},
		"treasury cannot fund it": {fees: &stubFees{rate: 10}, funds: 1_000},
	} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, "0x"+nonPalindromicTxID, 0, setup.funds)
			worker := f.worker(t, &stubNode{outcome: SendAccepted}, setup.fees)

			// The error is reported, not swallowed — except for insufficient
			// funds, which is a wait. Either way the RELEASE must have happened,
			// so a release failure here is itself the bug.
			if err := worker.ProcessNext(context.Background()); err != nil {
				t.Logf("ProcessNext reported: %v", err)
			}

			if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
				f.withdrawalID); got != "queued" {
				t.Fatalf("withdrawal is %s after a failed signing, want queued", got)
			}
			// And it is genuinely claimable again, not merely labelled queued.
			mustExec(t, f.db, `
				UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
				f.withdrawalID)
			if _, err := f.store.Claim(context.Background(), "worker-2",
				[]uuid.UUID{f.blockchainID}, time.Minute); err != nil {
				t.Fatalf("the released withdrawal could not be re-claimed: %v", err)
			}
		})
	}
}

// observeSpend runs the REAL canonical ingester over a transaction spending the
// given outpoints.
//
// It deliberately does not simulate the spend by writing bitcoin_utxos directly.
// The collision this lane was built around lived exactly at that seam — ingestion
// clears the reservation pointer, and a settlement that assumed otherwise could
// never run — so a fixture that bypassed the ingester would test a path
// production never takes.
func (f *outboundFixture) observeSpend(t *testing.T, spendHash string, outpoints []string) {
	t.Helper()
	// One block per observed spend, at an ascending position: a deployment settles
	// many withdrawals, and a fixture that could only ever see one spend is exactly
	// how a chain-wide join passed for a per-reservation one.
	f.spends++
	position := 9 + f.spends
	// The block hash must differ from the spending txid but stay well-formed.
	blockHash := fmt.Sprintf("0x%s%02x", strings.Repeat("c", 62), f.spends)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, position, blockHash, "0x"+strings.Repeat("77", 32))

	var policyID uuid.UUID
	if err := f.db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, f.blockchainID).Row().Scan(&policyID); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}
	// The fee and the success flag are what canonical ingestion records, and the
	// settlement trigger checks the posting against them. The Bitcoin decoder
	// derives the fee as inputs minus outputs; here it is read back from the
	// intent that signed this txid, which is the same number by construction.
	var feeSat int64
	if err := f.db.Raw(`
		SELECT COALESCE(max(fee_sat), 0) FROM bitcoin_transaction_intents
		 WHERE blockchain_id = ? AND txid = ?
	`, f.blockchainID, spendHash).Row().Scan(&feeSat); err != nil {
		t.Fatalf("read the intent fee: %v", err)
	}
	txID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, fee, raw_fee,
			effective_policy_id, effective_policy_version,
			confirmation_mode, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true,
			(?::numeric / 100000000), ?,
			?, 1, 'count', 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		txID, f.blockchainID, spendHash, blockID, position, blockHash,
		feeSat, strconv.FormatInt(feeSat, 10), policyID)

	eventID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, 'bitcoin_transfer', 'node', 'canonical',
			'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, blockID, position, blockHash, spendHash, spendHash)

	for index, outpoint := range outpoints {
		mustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
				address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, (-0.005)::numeric, '-0.005', 'balance_delta')`,
			uuid.New(), f.blockchainID, eventID, "in:"+outpoint, index, f.assetID, f.treasury)
	}

	ingester, err := bitcoinutxo.NewIngester(
		f.db, f.blockchainID, &chaincfg.SigNetParams, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatalf("build the ingester: %v", err)
	}
	if _, err := ingester.RunOnce(context.Background()); err != nil {
		t.Fatalf("ingest the spend: %v", err)
	}
}

// TestSettlementKeysOnTheCoinsNotTheRecordedHash is the money test for this lane.
//
// The reachable sequence: attempt 1 is accepted but its response is lost, so the
// lane records an unknown outcome and requeues; attempt 2 fee-bumps over the same
// coins and is rejected as a mempool conflict; attempt 1 then confirms. The
// withdrawal's recorded tx_hash is now the transaction that can NEVER confirm.
//
// A settlement keyed on tx_hash waits forever while the money has already moved.
// Keyed on the reservation's coins it settles correctly and corrects the hash.
func TestSettlementKeysOnTheCoinsNotTheRecordedHash(t *testing.T) {
	// Bitcoin settles WITHOUT a canonical fee effect, and migration 45 is what
	// permits that. On a UTXO chain no address pays the fee — it is inputs minus
	// outputs and the miner takes the difference — so the proof is the fee the
	// scanner recorded on the transaction, not an effect attributed to a payer.
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	// Attempt 1: accepted, then lost.
	first := f.claim(t)
	attemptOne, err := f.store.PrepareSignedTransaction(
		context.Background(), first.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), attemptOne, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAmbiguous, "", errors.New("connection reset")
		}); err != nil {
		t.Fatalf("first broadcast: %v", err)
	}

	// Attempt 2: a fee bump over the same coins, accepted by the node — so this
	// is the hash the withdrawal ends up recording.
	second := f.claim(t)
	bumped := f.request()
	bumped.FeeRateSatPerVByte = 40
	attemptTwo, err := f.store.PrepareSignedTransaction(
		context.Background(), second.Lease, f.signer, bumped)
	if err != nil {
		t.Fatalf("second prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), attemptTwo, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("second broadcast: %v", err)
	}
	if got := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != attemptTwo.TxID {
		t.Fatalf("withdrawal records %s, want attempt two %s", got, attemptTwo.TxID)
	}

	// But attempt ONE is what lands on chain.
	if attemptOne.TxID == attemptTwo.TxID {
		t.Fatal("the two attempts must be different transactions for this test to mean anything")
	}
	// ATTEMPT ONE's real hash is what lands, not the one the withdrawal recorded.
	f.observeSpend(t, attemptOne.TxID, []string{"0x" + nonPalindromicTxID + ":0"})

	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle: %v", err)
	}

	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
	// Both ledger holds became postings.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'consumed' AND settlement_posting_id IS NOT NULL
	`, f.withdrawalID); got != "2" {
		t.Fatalf("consumed holds = %s, want principal and network fee", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM project_asset_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("settlement postings = %s, want 2", got)
	}

	// And the merchant is told, by the transition itself, what was paid — with
	// the hash that actually landed, not the one the withdrawal had recorded.
	// Bitcoin wrote no withdrawal lifecycle event at all before migration 98.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM outbox_events AS event
		  JOIN withdrawals AS withdrawal ON withdrawal.id::text = event.aggregate_id
		 WHERE event.aggregate_type = 'withdrawal' AND withdrawal.id = ?
		   AND event.event_type = 'withdrawal.confirmed'
		   AND event.payload ->> 'tx_hash' = withdrawal.tx_hash
		   AND event.payload -> 'amounts' = jsonb_build_array(jsonb_build_object(
		           'chain_asset_id', withdrawal.chain_asset_id::text,
		           'amount', withdrawal.raw_amount))
	`, f.withdrawalID); got != "1" {
		t.Fatal("the confirmed Bitcoin withdrawal announced nothing, or not what it paid")
	}
}

// TestSettlementRefusesASpendItDidNotSign. The coins left the treasury, but
// nothing here can say the payee was the withdrawal's destination — so this is
// neither a settlement nor a failure, it is an operator's problem.
func TestSettlementRefusesASpendItDidNotSign(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}

	// Spent by a transaction this system never signed.
	f.observeSpend(t, "0x"+strings.Repeat("9f", 32), []string{"0x" + nonPalindromicTxID + ":0"})

	err = f.store.SettleNext(context.Background(), "settler-1")
	if !errors.Is(err, ErrUnrecognisedSpend) {
		t.Fatalf("settle returned %v, want ErrUnrecognisedSpend", err)
	}
	// The withdrawal is NOT advanced and NOT failed: it stays visible.
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want left alone at broadcast", got)
	}
}

// spentOutpoints is the reservation's coin set as the "in:<outpoint>" effect
// keys the Bitcoin decoder writes.
//
// It must be read BEFORE the spend is observed: the pointer it reads is the one
// the spend clears, which is the whole reason a spent coin has to carry the
// reservation forward in a column of its own.
func (f *outboundFixture) spentOutpoints(t *testing.T, reservationID uuid.UUID) []string {
	t.Helper()
	held := f.reservedOutpoints(t, reservationID)
	if held == "" {
		t.Fatalf("reservation %s holds no coins", reservationID)
	}
	return strings.Split(held, ",")
}

// TestEveryBitcoinWithdrawalSettlesNotJustTheFirst.
//
// Three ordinary withdrawals on ONE network: no ambiguity, no fee bump, no
// foreign spend, each spending its own coin and each landing exactly as signed.
// Every one of them must settle.
//
// This is the shape that was broken, and it broke silently in the worst
// direction: settlement joined coins to the reservation on the network alone, so
// its "were these coins spent by one transaction?" guard counted every Bitcoin
// spend the deployment had ever made. The first withdrawal settled; the second
// was refused as an unrecognised spend and so was every one after it, each
// stranded in `broadcast` with its ledger holds live against money that had
// already left the treasury.
func TestEveryBitcoinWithdrawalSettlesNotJustTheFirst(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)
	f.fund(t, "0x"+nonPalindromicTxID, 1, 900_000)
	f.fund(t, "0x"+nonPalindromicTxID, 2, 900_000)

	withdrawalID := f.withdrawalID
	for round := 1; round <= 3; round++ {
		if round > 1 {
			withdrawalID = f.seedWithdrawal(t, "0.005")
		}
		execution := f.claim(t)
		prepared, err := f.store.PrepareSignedTransaction(
			context.Background(), execution.Lease, f.signer, f.request())
		if err != nil {
			t.Fatalf("round %d prepare: %v", round, err)
		}
		if prepared.WithdrawalID != withdrawalID {
			t.Fatalf("round %d signed withdrawal %s, want %s",
				round, prepared.WithdrawalID, withdrawalID)
		}
		outpoints := f.spentOutpoints(t, prepared.CoinReservationID)
		if _, err := f.store.Broadcast(context.Background(), prepared, 0,
			func(context.Context, []byte) (SendOutcome, string, error) {
				return SendAccepted, "node-1", nil
			}); err != nil {
			t.Fatalf("round %d broadcast: %v", round, err)
		}
		f.observeSpend(t, prepared.TxID, outpoints)

		if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
			t.Fatalf("round %d settle: %v", round, err)
		}
		if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
			withdrawalID); got != "confirmed" {
			t.Fatalf("round %d withdrawal is %s, want confirmed", round, got)
		}
	}
	// And nothing is left holding the project's money: three payments, six holds,
	// all of them converted into postings.
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations WHERE status = 'active'
	`); got != "0" {
		t.Fatalf("%s ledger holds are still active after three settlements", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM project_asset_postings
		 WHERE source_type = 'withdrawal_settlement'
	`); got != "6" {
		t.Fatalf("settlement postings = %s, want 6", got)
	}
}

// TestAReservationSpentByTwoTransactionsIsRefused keeps the guard the fix had to
// see through, rather than around.
//
// One reservation, two coins, and they leave under DIFFERENT transactions: ours
// takes one, something nobody here signed takes the other. Settling would mean
// picking one of the two and posting against it, which is a guess about where
// the money went — so this is neither a settlement nor a failure, it is an
// operator's problem, and it must still be said out loud now that the query
// looks at the right coins.
func TestAReservationSpentByTwoTransactionsIsRefused(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 300_000)
	f.fund(t, "0x"+nonPalindromicTxID, 1, 300_000)

	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	outpoints := f.spentOutpoints(t, prepared.CoinReservationID)
	if len(outpoints) != 2 {
		t.Fatalf("the reservation holds %d coins, want the two this test spends apart",
			len(outpoints))
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}

	// Our transaction takes the first coin...
	f.observeSpend(t, prepared.TxID, outpoints[:1])
	// ...and a transaction this system never signed takes the second, which is
	// what consumes the reservation and makes settlement look.
	f.observeSpend(t, "0x"+strings.Repeat("9f", 32), outpoints[1:])

	err = f.store.SettleNext(context.Background(), "settler-1")
	if !errors.Is(err, ErrUnrecognisedSpend) {
		t.Fatalf("settle returned %v, want ErrUnrecognisedSpend", err)
	}
	if !strings.Contains(err.Error(), "coins were spent by 2 different transactions") {
		t.Fatalf("settle was refused for the wrong reason: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want left alone at broadcast", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("active holds = %s, want both kept until an operator has looked", got)
	}
}

// migration75Backfill reads the recovery statement out of the file the
// deployment actually runs, so this test cannot pass against a backfill the
// migration does not ship.
func migration75Backfill(t *testing.T) string {
	t.Helper()
	body, err := os.ReadFile(
		"../../migrations/75_bitcoin_records_which_reservation_spent_a_coin.up.sql")
	if err != nil {
		t.Fatalf("read migration 75: %v", err)
	}
	const marker = "UPDATE public.bitcoin_utxos AS coin"
	if strings.Count(string(body), marker) != 1 {
		t.Fatalf("migration 75 no longer holds exactly one %q", marker)
	}
	statement := string(body)[strings.Index(string(body), marker):]
	end := strings.Index(statement, ";")
	if end < 0 {
		t.Fatal("migration 75's backfill statement is unterminated")
	}
	return statement[:end+1]
}

// TestAWithdrawalStrandedBeforeTheAttributionExistedIsRecovered.
//
// The fix is not enough on its own. A deployment that has already settled its
// one Bitcoin withdrawal holds spent coins that say nothing about which
// reservation spent them, and the withdrawals behind them stay in `broadcast`
// with their holds live — money gone, ledger still holding it — for as long as
// the rows stay that way. Migration 75's backfill is what lets them finish, and
// it is only trustworthy if it can be shown to move one.
func TestAWithdrawalStrandedBeforeTheAttributionExistedIsRecovered(t *testing.T) {
	f := newOutboundFixture(t)
	coin := f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	execution := f.claim(t)
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), prepared, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}

	// THE PRE-MIGRATION SPEND, written the way the ingester used to write it:
	// the coin marked spent, the reservation pointer cleared, and nothing at all
	// recorded about which reservation it was spent under. No UPDATE can produce
	// this shape any more — the attribution is write-once — so it is spelled out
	// here rather than reached by running the current ingester.
	mustExec(t, f.db, `
		UPDATE bitcoin_utxos
		   SET status = 'spent', reserved_by_reservation_id = NULL,
		       spent_by_txid = ?, spent_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'reserved'`, prepared.TxID, coin)
	mustExec(t, f.db, `
		UPDATE bitcoin_utxo_reservations
		   SET status = 'consumed', lease_owner = NULL, lease_acquired_at = NULL,
		       lease_expires_at = NULL, terminal_at = clock_timestamp(),
		       updated_at = clock_timestamp()
		 WHERE id = ? AND status = 'active'`, prepared.CoinReservationID)
	// The chain side is ingested normally. The coin is already spent, so the
	// ingester has nothing left to attribute — exactly the deployment's position.
	f.observeSpend(t, prepared.TxID, []string{"0x" + nonPalindromicTxID + ":0"})

	if err := f.store.SettleNext(context.Background(), "settler-1"); !errors.Is(
		err, ErrNothingToSettle) {
		t.Fatalf("the stranded withdrawal settled as %v, want ErrNothingToSettle", err)
	}

	mustExec(t, f.db, migration75Backfill(t))

	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle after the backfill: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "confirmed" {
		t.Fatalf("the recovered withdrawal is %s, want confirmed", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "0" {
		t.Fatalf("%s ledger holds survived the recovered settlement", got)
	}
}

// acknowledgingNode answers the way bitcoind does for a transaction it already
// holds (RPC_VERIFY_ALREADY_IN_UTXO_SET, -27): accepted, with NO txid echoed
// back. captureNode above returns a reference, which is why it could not see
// this — and the crash-after-send case, the one recovery exists for, is
// precisely the case that produces this answer.
type acknowledgingNode struct{ wire []byte }

func (n *acknowledgingNode) SendRaw(_ context.Context, wire []byte) (SendOutcome, string, error) {
	n.wire = wire
	return SendAccepted, "", nil
}

func TestRecoveryCompletesWhenTheNodeAlreadyHasTheTransaction(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	execution, err := f.store.Claim(context.Background(), "worker-that-dies",
		[]uuid.UUID{f.blockchainID}, 5*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	f.awaitLapsedLease(t)

	node := &acknowledgingNode{}
	if err := f.worker(t, node, &stubFees{rate: 10}).
		ProcessNext(context.Background()); err != nil {
		t.Fatalf("recover a send the node already has: %v", err)
	}

	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want broadcast — the recovery rolled back", got)
	}
	// The attempt must carry a reference: an accepted attempt without one is
	// refused by migration 8, which is what rolled the whole recovery back.
	if got := f.scalar(t, `
		SELECT provider_reference FROM outbound_broadcast_attempts WHERE id = ?
	`, prepared.BroadcastAttemptID); got != prepared.TxID {
		t.Fatalf("attempt reference = %q, want the sent transaction's id %s", got, prepared.TxID)
	}
}
