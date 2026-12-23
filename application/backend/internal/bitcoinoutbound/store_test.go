package bitcoinoutbound

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/bitcoinutxo"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/withdrawalreaper"

	"github.com/btcsuite/btcd/btcec/v2"
	"github.com/btcsuite/btcd/chaincfg/v2"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

type outboundFixture struct {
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
	spends       int
	// What a payout's spend pays its destination: the whole amount when empty.
	credited string
}

func newOutboundFixture(t *testing.T) *outboundFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	key := testKey(1)
	treasury, script := taprootAddress(t, key)

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Bitcoin', 'BTC')`, coinID, "btc-"+suffix)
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

// A withdrawal reservation is refused without exactly one healthy canonical checkpoint.
func (f *outboundFixture) seedCheckpoint(t *testing.T) {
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
		) VALUES (?, ?, 'live:bitcoin:canonical:v1', 1, ?, ?, 1, 1, 0, ?,
			now(), now(), false, 0, now(), now())`,
		uuid.New(), f.blockchainID, blockID, hash, hash)
}

func (f *outboundFixture) seedAccount(t *testing.T) {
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
		) VALUES (?, ?, ?, ?, 'credit', 1::numeric, 'adjustment',
			'operator_adjustment', ?, 'operator@example.test', now())`,
		uuid.New(), accountID, f.blockchainID, f.assetID, auditID)
}

func (f *outboundFixture) seedProvenance(t *testing.T) (uuid.UUID, uuid.UUID) {
	t.Helper()
	blockHash := strings.Repeat("22", 32)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, 5, ?, ?, now(), 'canonical', now(), now())`,
		blockID, f.blockchainID, blockHash, strings.Repeat("33", 32))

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
			inclusion_block_hash, state, effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 5, ?, 'confirmed', ?, 1, 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		chainTxID, f.blockchainID, strings.Repeat("44", 32), blockID, blockHash, policyID)
	return blockID, chainTxID
}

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
	// A real signet P2TR address: the signer derives its script.
	destination, _ := taprootAddress(t, testKey(7))
	return f.seedWithdrawalTo(t, amount, destination)
}

func (f *outboundFixture) seedWithdrawalTo(t *testing.T, amount, destination string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			fee_policy, status, max_attempts, next_attempt_at, requested_by,
			created_at, updated_at, external_id
		) VALUES (?, ?, ?, ?::numeric, 'address', ?,
			'normal', 'queued', 10, now(), 'outbound-test', now(), now(), gen_random_uuid()::text)`,
		id, f.blockchainID, f.assetID, amount, destination)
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

func TestABitcoinWithdrawalSignsAndBroadcasts(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)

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
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("active ledger holds = %s, want principal and network fee", got)
	}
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

func TestARejectedSendRequeuesAndKeepsTheCoins(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)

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
	if got := f.scalar(t, `
		SELECT status FROM bitcoin_utxos WHERE blockchain_id = ?
	`, f.blockchainID); got != "reserved" {
		t.Fatalf("coin is %s after a rejection, want still reserved", got)
	}
}

func TestARetrySpendsTheSameCoins(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	// A second coin, so the retry could choose differently.
	f.fund(t, strings.Repeat("5a", 32), 0, 5_000_000)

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

func (f *outboundFixture) reservedOutpoints(t *testing.T, reservationID uuid.UUID) string {
	t.Helper()
	return f.scalar(t, `
		SELECT COALESCE(string_agg(txid || ':' || vout, ',' ORDER BY txid, vout), '')
		  FROM bitcoin_utxos WHERE reserved_by_reservation_id = ?
	`, reservationID)
}

func TestAnUnknownSendAlsoRequeues(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)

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

// A worker whose claim lapsed and was taken again records nothing over the new claim, whatever its node answered.
func TestABitcoinSendUnderAPassedFenceMovesNothing(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	prepared, err := f.store.PrepareSignedTransaction(context.Background(), f.claim(t).Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("prepare: %v", err)
	}
	state := func() string {
		t.Helper()
		return f.scalar(t, `
			SELECT withdrawal.status || '/' || withdrawal.attempt_count || '/' || COALESCE(withdrawal.lease_owner, '-')
			    || '/' || (SELECT string_agg(status, ',') FROM outbound_broadcast_attempts)
			  FROM withdrawals AS withdrawal WHERE withdrawal.id = ?`, f.withdrawalID)
	}
	const claimed = "signing/1/worker-1/started"
	send := func(prepared PreparedTransaction, outcome SendOutcome, answer error) error {
		_, err := f.store.Broadcast(context.Background(), prepared, 0,
			func(context.Context, []byte) (SendOutcome, string, error) { return outcome, prepared.TxID, answer })
		return err
	}
	passed := prepared
	passed.WithdrawalFencingToken--
	for outcome, answer := range map[SendOutcome]error{
		SendAccepted: nil, SendRejected: errors.New("bad-txns"), SendAmbiguous: errors.New("no answer"),
	} {
		if err := send(passed, outcome, answer); !errors.Is(err, ErrStateConflict) || state() != claimed {
			t.Fatalf("a send %s under a passed fence = %v and the payout %s, want ErrStateConflict and %s",
				outcome, err, state(), claimed)
		}
	}
	if err := send(prepared, SendAccepted, nil); err != nil || state() != "broadcast/1/-/accepted" {
		t.Fatalf("the claim's own send = %v and the payout %s, want it broadcast", err, state())
	}
}

func TestACrashAfterSendingIsRecovered(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)

	// Short enough to lapse in the test; the schema refuses shortening a lease afterwards.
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

	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, 5*time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("a signed withdrawal was requeued for re-signing: %v", err)
	}

	// Through the worker: a recovery nothing calls would look like a lane with nothing to recover.
	node := &captureNode{}
	if err := f.worker(t, node, &stubFees{rate: 10}).
		ProcessNext(context.Background()); err != nil {
		t.Fatalf("recover the stranded send: %v", err)
	}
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
	// The stranded send is closed unknown; its bytes go out again under an attempt of their own.
	if got := f.scalar(t, `
		SELECT string_agg(status, ',' ORDER BY started_at) FROM outbound_broadcast_attempts
		 WHERE signed_transaction_intent_id = ?
	`, prepared.SignedTransactionIntentID); got != "ambiguous,accepted" {
		t.Fatalf("the stranded send and its re-send are %s, want ambiguous,accepted", got)
	}

	// And it settles to the same terminal accounting as a payout that never crashed.
	f.observeSpend(t, prepared.TxID, []string{nonPalindromicTxID + ":0"})
	if err := f.store.SettleNext(context.Background(), "settler"); err != nil {
		t.Fatalf("settle the recovered withdrawal: %v", err)
	}
	if got := f.terminalAccounting(t); got != settledAccounting() {
		t.Fatalf("a recovered crash ends at %+v, want %+v", got, settledAccounting())
	}
}

func TestACrashBeforeSigningIsRequeued(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)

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
	if retry.Lease.FencingToken <= execution.Lease.FencingToken {
		t.Fatalf("recovered fence %d does not exceed the dead worker's %d",
			retry.Lease.FencingToken, execution.Lease.FencingToken)
	}
	if got := f.scalar(t, `SELECT last_error FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "signing_lease_expired" {
		t.Fatalf("recorded reason %q, want signing_lease_expired", got)
	}
}

// A claim on the last attempt that dies before signing goes back to the queue, where the reaper ends it, even with
// nothing else to claim.
func TestAStrandedLastAttemptIsRequeuedWithNothingElseToClaim(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	if _, err := f.store.Claim(context.Background(), "worker-that-dies",
		[]uuid.UUID{f.blockchainID}, 2*time.Second); err != nil {
		t.Fatalf("claim: %v", err)
	}
	mustExec(t, f.db, `UPDATE withdrawals SET max_attempts = attempt_count, updated_at = clock_timestamp() WHERE id = ?`,
		f.withdrawalID)
	f.awaitLapsedLease(t)
	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, 5*time.Minute); !errors.Is(err, ErrNoWork) {
		t.Fatalf("claim = %v, want nothing to claim", err)
	}
	reaper, err := withdrawalreaper.NewStore(f.db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := reaper.FailExhausted(context.Background(), []uuid.UUID{f.blockchainID}, 50); err != nil {
		t.Fatalf("reap: %v", err)
	}
	if got := f.scalar(t, `SELECT status || '/' || attempt_count || '/' || COALESCE(failure_code, '-')
		 FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "failed/1/attempts_exhausted" {
		t.Fatalf("the stranded last attempt is %s, want failed/1/attempts_exhausted", got)
	}
}

// Both states on purpose: requeue and resend check expiry with separate predicates.
func TestALiveSigningLeaseIsNotStolen(t *testing.T) {
	t.Parallel()
	for name, signed := range map[string]bool{
		"before signing": false,
		"after signing":  true,
	} {
		t.Run(name, func(t *testing.T) {
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)

			execution := f.claim(t)
			if signed {
				if _, err := f.store.PrepareSignedTransaction(
					context.Background(), execution.Lease, f.signer, f.request()); err != nil {
					t.Fatalf("prepare: %v", err)
				}
			}

			if closed, err := f.store.CloseStrandedSends(context.Background(),
				[]uuid.UUID{f.blockchainID}); err != nil || closed != 0 {
				t.Fatalf("a live send was closed underneath its own worker: %d, %v", closed, err)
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

type captureNode struct{ wire []byte }

func (n *captureNode) SendRaw(_ context.Context, wire []byte) (SendOutcome, string, error) {
	n.wire = wire
	return SendAccepted, "txn-already-known", nil
}

func (n *captureNode) TestMempoolAccept(context.Context, []byte) (string, error) { return "", nil }

// Waits on the database clock; the Go clock is only the timeout.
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

func TestSigningRefusesAnUnfundedTreasury(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	// Exactly the payment, nothing for the fee: past the claim gate (amount only), refused by signing.
	f.fund(t, nonPalindromicTxID, 0, 500_000)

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

type stubNode struct {
	outcome SendOutcome
	err     error
	calls   int
}

func (s *stubNode) SendRaw(context.Context, []byte) (SendOutcome, string, error) {
	s.calls++
	return s.outcome, "", s.err
}

func (s *stubNode) TestMempoolAccept(context.Context, []byte) (string, error) { return "", nil }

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

func TestAFailedSigningReleasesTheClaim(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	// Past the gate, refused by signing: this key is not the network's bound signer.
	other, _ := taprootAddress(t, testKey(2))
	f.signer = testSigner(t, testKey(2), other)
	worker := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})

	err := worker.ProcessNext(context.Background())
	if !errors.Is(err, ErrNotAdmitted) {
		t.Fatalf("ProcessNext = %v, want the signer's refusal", err)
	}
	if got := f.scalar(t, `
		SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-') FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued/1/signing_failed" {
		t.Fatalf("withdrawal is %s after a failed signing, want queued/1/signing_failed", got)
	}
	mustExec(t, f.db, `
		UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`,
		f.withdrawalID)
	if _, err := f.store.Claim(context.Background(), "worker-2",
		[]uuid.UUID{f.blockchainID}, time.Minute); err != nil {
		t.Fatalf("the released withdrawal could not be re-claimed: %v", err)
	}
}

// Runs the real ingester: writing bitcoin_utxos directly would skip the pointer handoff settlement depends on.
func (f *outboundFixture) observeSpend(t *testing.T, spendHash string, outpoints []string) {
	t.Helper()
	f.recordSpend(t, spendHash, outpoints)
	f.ingest(t)
}

// The scanner holds the confirmed spend; the UTXO ingester has not applied it yet.
func (f *outboundFixture) recordSpend(t *testing.T, spendHash string, outpoints []string) {
	t.Helper()
	// One block per spend: a single-spend fixture let a chain-wide join pass for a per-reservation one.
	f.spends++
	position := 9 + f.spends
	// The block hash must differ from the spending txid but stay well-formed.
	blockHash := fmt.Sprintf("%s%02x", strings.Repeat("c", 62), f.spends)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
		blockID, f.blockchainID, position, blockHash, strings.Repeat("77", 32))

	var policyID uuid.UUID
	if err := f.db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, f.blockchainID).Row().Scan(&policyID); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}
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
			effective_policy_id, effective_policy_version, required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'confirmed', true,
			(?::numeric / 100000000), ?,
			?, 1, 1, 1, 0, 100,
			now(), now(), false, now(), now())`,
		txID, f.blockchainID, spendHash, blockID, position, blockHash,
		feeSat, strconv.FormatInt(feeSat, 10), policyID)

	eventID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key,
			tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'bitcoin_transfer', 'node', 'canonical',
			'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, blockID, position, blockHash, txID, spendHash, spendHash)

	for index, outpoint := range outpoints {
		mustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
				address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, (-0.005)::numeric, '-0.005', 'balance_delta')`,
			uuid.New(), f.blockchainID, eventID, "in:"+outpoint, index, f.assetID, f.treasury)
	}
	// A payout's spend pays its destination; a spend nobody here signed pays someone else.
	if f.scalar(t, `SELECT count(*) FROM bitcoin_transaction_intents WHERE txid = ?`, spendHash) != "0" {
		if f.credited != "" {
			testutil.RecordShortPayoutTransfer(t, f.db, txID, f.credited)
		} else {
			testutil.RecordPayoutTransfer(t, f.db, txID)
		}
	}
}

func (f *outboundFixture) ingest(t *testing.T) {
	t.Helper()
	ingester, err := bitcoinutxo.NewIngester(
		f.db, f.blockchainID, &chaincfg.SigNetParams, bitcoinutxo.IngestConfig{})
	if err != nil {
		t.Fatalf("build the ingester: %v", err)
	}
	if _, err := ingester.RunOnce(context.Background()); err != nil {
		t.Fatalf("ingest the spend: %v", err)
	}
}

func TestSettlementKeysOnTheCoinsNotTheRecordedHash(t *testing.T) {
	t.Parallel()
	// Bitcoin settles without a fee effect: no address pays the fee, so the proof is the scanner's recorded fee.
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)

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

	if attemptOne.TxID == attemptTwo.TxID {
		t.Fatal("the two attempts must be different transactions for this test to mean anything")
	}
	f.observeSpend(t, attemptOne.TxID, []string{nonPalindromicTxID + ":0"})

	if err := f.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle: %v", err)
	}

	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'consumed' AND settlement_posting_id IS NOT NULL
	`, f.withdrawalID); got != "2" {
		t.Fatalf("consumed holds = %s, want principal and network fee", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM ledger_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, f.withdrawalID); got != "2" {
		t.Fatalf("settlement postings = %s, want 2", got)
	}

	if got := f.scalar(t, `
		SELECT count(*)::text FROM outbox_events AS event
		  JOIN withdrawals AS withdrawal ON withdrawal.id::text = event.aggregate_id
		 WHERE event.aggregate_type = 'withdrawal' AND withdrawal.id = ?
		   AND event.event_type = 'payout.confirmed'
		   AND event.payload ->> 'tx_hash' = withdrawal.tx_hash
		   AND event.payload ->> 'asset_id' = withdrawal.chain_asset_id::text
		   AND event.payload ->> 'amount' = withdrawal.amount::text
	`, f.withdrawalID); got != "1" {
		t.Fatal("the confirmed Bitcoin withdrawal announced nothing, or not what it paid")
	}
}

func TestSettlementRefusesASpendItDidNotSign(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)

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

	f.observeSpend(t, strings.Repeat("9f", 32), []string{nonPalindromicTxID + ":0"})

	err = f.store.SettleNext(context.Background(), "settler-1")
	if !errors.Is(err, ErrUnrecognisedSpend) {
		t.Fatalf("settle returned %v, want ErrUnrecognisedSpend", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "broadcast" {
		t.Fatalf("withdrawal is %s, want left alone at broadcast", got)
	}
}

// Read before observing the spend: the spend clears the pointer this reads.
func (f *outboundFixture) spentOutpoints(t *testing.T, reservationID uuid.UUID) []string {
	t.Helper()
	held := f.reservedOutpoints(t, reservationID)
	if held == "" {
		t.Fatalf("reservation %s holds no coins", reservationID)
	}
	return strings.Split(held, ",")
}

func TestEveryBitcoinWithdrawalSettlesNotJustTheFirst(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	f.fund(t, nonPalindromicTxID, 1, 900_000)
	f.fund(t, nonPalindromicTxID, 2, 900_000)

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
	if got := f.scalar(t, `
		SELECT count(*)::text FROM withdrawal_reservations WHERE status = 'active'
	`); got != "0" {
		t.Fatalf("%s ledger holds are still active after three settlements", got)
	}
	if got := f.scalar(t, `
		SELECT count(*)::text FROM ledger_postings
		 WHERE source_type = 'withdrawal_settlement'
	`); got != "6" {
		t.Fatalf("settlement postings = %s, want 6", got)
	}
}

func TestAReservationSpentByTwoTransactionsIsRefused(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 300_000)
	f.fund(t, nonPalindromicTxID, 1, 300_000)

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

	f.observeSpend(t, prepared.TxID, outpoints[:1])
	f.observeSpend(t, strings.Repeat("9f", 32), outpoints[1:])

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

// Answers like bitcoind for an already-mined tx (-27): accepted, with no txid echoed.
type acknowledgingNode struct{ wire []byte }

func (n *acknowledgingNode) SendRaw(_ context.Context, wire []byte) (SendOutcome, string, error) {
	n.wire = wire
	return SendAccepted, "", nil
}

func (n *acknowledgingNode) TestMempoolAccept(context.Context, []byte) (string, error) {
	return "", nil
}

func TestRecoveryCompletesWhenTheNodeAlreadyHasTheTransaction(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)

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
	// The stranded send is closed unknown; the node's acknowledgement lands on the re-send's own attempt.
	if got, want := f.scalar(t, `
		SELECT string_agg(status || ':' || COALESCE(provider_reference, '-'), ',' ORDER BY started_at)
		  FROM outbound_broadcast_attempts WHERE signed_transaction_intent_id = ?
	`, prepared.SignedTransactionIntentID), "ambiguous:-,accepted:"+prepared.TxID; got != want {
		t.Fatalf("the stranded send and its re-send are %s, want %s", got, want)
	}
}
