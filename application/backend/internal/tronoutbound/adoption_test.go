package tronoutbound

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fmt"
	"github.com/devforth/fiatless/application/backend/internal/chainhash"
	"math/big"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/crypto"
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

type adoptionFixture struct {
	db           *gorm.DB
	store        *Store
	signer       *adoptionSigner
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
	// The deposit keys a gas top-up's destination is checked by; a fixture without deposits has none.
	keys *DepositKeys
}

type adoptionSigner struct {
	key     *ecdsa.PrivateKey
	address string
	signed  int
}

func (s *adoptionSigner) Address() string { return s.address }

func (s *adoptionSigner) Sign(digest []byte) ([]byte, error) {
	s.signed++
	return crypto.Sign(digest, s.key)
}

func newAdoptionFixture(t *testing.T) adoptionFixture {
	t.Helper()
	return newAdoptionFixtureFor(t, "")
}

// "" picks an ordinary destination; the column is immutable once the row exists.
func newAdoptionFixtureFor(t *testing.T, destinationAddress string) adoptionFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)

	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := tronaddress.NewTronAddressFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	signer := &adoptionSigner{key: key, address: parsed.String()}

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	accountID, withdrawalID := uuid.New(), uuid.New()

	mustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Tronix', 'TRX')`, coinID, "trx-"+suffix)
	mustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Tron adoption test', 'TRX', ?)`,
		blockchainID, chainID, string(models.TronTestnetNile))

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0xcd8690dc",
		NativeDecimals: 6, RequiredConfirmations: 20,
		ProvisioningReason: "tron adoption test", VerificationSource: "test",
	}}, "tron-adoption-test"); err != nil {
		t.Fatalf("provision the canonical Tron configuration: %v", err)
	}

	mustExec(t, db, `
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, 'tron-local', 'bip44', 195, ?, ?, now(),
			'tron-adoption-test', 'test binding', now())`,
		blockchainID, signer.Address(), "m/44'/195'/0'/0/0")

	mustExec(t, db, `
		INSERT INTO ledger_accounts (
			id, blockchain_id, chain_asset_id, status, metadata
		) VALUES (?, ?, ?, 'active', '{"tron_adoption_test":true}'::jsonb)`,
		accountID, blockchainID, assetID)

	auditID := uuid.New()
	mustExec(t, db, `
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at
		) VALUES (?, 'system', 'tron-adoption-test', 'tron.balance.seed',
			'ledger_account', ?, '{}'::jsonb, now(), now())`,
		auditID, accountID.String())
	mustExec(t, db, `
		INSERT INTO ledger_postings (
			id, ledger_account_id, blockchain_id, chain_asset_id,
			direction, amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, 'credit', 100::numeric, 'adjustment',
			'operator_adjustment', ?, 'tron-adoption-test', now(), now())`,
		uuid.New(), accountID, blockchainID, assetID, auditID)

	if destinationAddress == "" {
		destination := make([]byte, 21)
		destination[0], destination[20] = 0x41, 0x22
		parsedDestination, err := tronaddress.NewTronAddressFromBytes(destination)
		if err != nil {
			t.Fatal(err)
		}
		destinationAddress = parsedDestination.String()
	}
	mustExec(t, db, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id,
			amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at, external_id
		) VALUES (?, ?, ?, 2.5, 'address', ?,
			'normal', 'queued', now(), 'tron-adoption-test', now(), now(), gen_random_uuid()::text)`,
		withdrawalID, blockchainID, assetID, destinationAddress)

	// The spend gate refuses a reservation without a healthy canonical checkpoint.
	blockID := uuid.New()
	mustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, 1, ?, ?, now(),
			'canonical', now(), now())`, blockID, blockchainID, tronBlockID(1), tronBlockID(0))
	mustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id,
			last_block_hash, allowlist_revision, version, observed_position,
			observed_hash, node_heads_observed_at, last_successful_scan_at,
			scanner_stale, scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:tron:canonical:v1', 2, ?, ?, 1, 1, 1,
			?, now(), now(), false, 0, now(), now())`,
		uuid.New(), blockchainID, blockID, tronBlockID(1), tronBlockID(1))

	store, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return adoptionFixture{
		db: db, store: store, signer: signer, blockchainID: blockchainID,
		assetID: assetID, withdrawalID: withdrawalID,
	}
}

// A block id as the scanner stores it: bare hex, the height in its first eight bytes.
func tronBlockID(position int64) string {
	return fmt.Sprintf("%016x", position) + strings.Repeat("b1", 24)
}

func mustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %s: %v", strings.TrimSpace(strings.SplitN(
			strings.TrimSpace(query), "\n", 2)[0]), err)
	}
}

func (f adoptionFixture) scalar(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return count
}

func (f adoptionFixture) networks() []uuid.UUID { return []uuid.UUID{f.blockchainID} }

// Leaves the withdrawal in `signing` after a send whose outcome is unknown.
func (f adoptionFixture) signAmbiguously(
	t *testing.T, window time.Duration,
) PreparedTransaction {
	t.Helper()
	execution, err := f.store.Claim(
		context.Background(), "tron-worker", f.networks(), 2*time.Minute)
	if err != nil {
		t.Fatalf("claim the Tron withdrawal: %v", err)
	}
	reference := make([]byte, 32)
	for index := range reference {
		reference[index] = byte(index + 1)
	}
	prepared, err := f.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, f.signer, SigningRequest{
			Reference:       ReferenceBlock{Number: 1, ID: reference},
			ExpirationAfter: window,
			MaximumFeeSun:   big.NewInt(1_100_000),
			ProviderID:      "tron-node",
		})
	if err != nil {
		t.Fatalf("sign the Tron transaction: %v", err)
	}
	outcome, err := f.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return "", "", errors.New("connection reset")
		})
	if err != nil {
		t.Fatalf("record the ambiguous broadcast: %v", err)
	}
	if outcome != SendAmbiguous {
		t.Fatalf("outcome = %s, want ambiguous", outcome)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'signing'
	`, f.withdrawalID); got != 1 {
		t.Fatal("an ambiguous send did not leave the withdrawal in signing")
	}
	return prepared
}

func (f adoptionFixture) worker(t *testing.T) *Worker {
	t.Helper()
	return f.workerWith(t, stubNode{})
}

func (f adoptionFixture) workerWith(t *testing.T, node Node) *Worker {
	t.Helper()
	worker, err := NewWorker(f.store, node, f.signer, WorkerConfig{
		Owner: "tron-recovery", NetworkIDs: f.networks(),
		LeaseDuration: 2 * time.Minute, ExpirationWindow: time.Minute,
		MaximumFeeSun: big.NewInt(1_100_000), RetryDelay: 0,
		ProviderID: "tron-node", Absence: agreeingTronscan{},
	})
	if err != nil {
		t.Fatalf("build the recovery worker: %v", err)
	}
	return worker
}

func (f adoptionFixture) seedDetectedTransaction(t *testing.T, txHash string) {
	t.Helper()
	var blockID uuid.UUID
	if err := f.db.Raw(`
		SELECT id FROM chain_blocks WHERE blockchain_id = ? ORDER BY position LIMIT 1
	`, f.blockchainID).Row().Scan(&blockID); err != nil {
		t.Fatalf("load the canonical block: %v", err)
	}
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, state, inclusion_block_id,
			inclusion_position, inclusion_block_hash, effective_policy_id,
			effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, 'detected', ?, 1, ?, ?, 1,
			20, 0, 20, 0, now(), false, now(), now())`,
		uuid.New(), f.blockchainID, txHash, blockID, tronBlockID(1), f.confirmationPolicyID(t))
}

func (f adoptionFixture) confirmationPolicyID(t *testing.T) uuid.UUID {
	t.Helper()
	var policyID uuid.UUID
	if err := f.db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, f.blockchainID).Row().Scan(&policyID); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}
	return policyID
}

// With the fee effect Tron emits: settlement requires it on this family.
func (f adoptionFixture) observeInclusion(t *testing.T, txHash string, feeSun int64) {
	t.Helper()
	f.observeOutcome(t, txHash, feeSun, true)
}

// succeeded=false is REVERT or OUT_OF_ENERGY; the decoder emits the fee event whenever the fee is positive.
func (f adoptionFixture) observeOutcome(
	t *testing.T, txHash string, feeSun int64, succeeded bool,
) {
	t.Helper()
	f.observe(t, txHash, feeSun, succeeded, succeeded)
}

// A succeeded receipt that moved nothing, as a TRC-20 returning false leaves: its fee alone.
func (f adoptionFixture) observeOutcomeMovingNothing(t *testing.T, txHash string, feeSun int64) {
	t.Helper()
	f.observe(t, txHash, feeSun, true, false)
}

func (f adoptionFixture) observe(t *testing.T, txHash string, feeSun int64, succeeded, moved bool) {
	t.Helper()
	blockHash := "0x" + strings.Repeat("5b", 32)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, 42, ?, ?, now(), 'canonical', now(), now())`,
		blockID, f.blockchainID, blockHash, "0x"+strings.Repeat("5c", 32))

	// Must match the effective policy: a trigger refuses a mismatched requirement snapshot.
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
	txID := uuid.New()
	feeDisplay := decimal.NewFromInt(feeSun).Shift(-6).String()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 42, ?, 'confirmed', ?, ?, ?::numeric, ?,
			?, ?, ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, blockID, blockHash, succeeded,
		f.signer.Address(), feeDisplay, strconv.FormatInt(feeSun, 10), policyID,
		version, required, required)
	if moved {
		testutil.RecordPayoutTransfer(t, f.db, txID)
	}

	if feeSun == 0 {
		// Free (staked bandwidth): no fee event exists, as the decoder writes it.
		return
	}
	eventID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'tron_transaction_fee', 'node', 'canonical',
			'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, blockID, blockHash, txID,
		"tron:"+txHash+":fee", txHash)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, (-?::numeric), ?, 'fee')`,
		uuid.New(), f.blockchainID, eventID, "payer:"+f.signer.Address(),
		f.assetID, f.signer.Address(), feeDisplay,
		"-"+strconv.FormatInt(feeSun, 10))
}

func (f adoptionFixture) waitForExpiry(t *testing.T, expiration time.Time) {
	t.Helper()
	f.waitForClock(t, expiration)
	f.ingestPastExpiry(t)
}

// ingestPastExpiry commits a block stamped now and buries it below the scanner's rewind depth.
func (f adoptionFixture) ingestPastExpiry(t *testing.T) {
	t.Helper()
	var now time.Time
	if err := f.db.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		t.Fatalf("read the database time: %v", err)
	}
	f.ingestBlockAt(t, now)
	f.buryChain(t, chaintron.AbsenceProofDepth)
}

func (f adoptionFixture) ingestBlockAt(t *testing.T, blockTime time.Time) {
	t.Helper()
	position := f.scalar(t, `
		SELECT next_position FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = 'live:tron:canonical:v1'`, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'canonical', now(), now())`,
		uuid.New(), f.blockchainID, position, tronBlockID(position), tronBlockID(position-1), blockTime)
	testutil.MoveCheckpoint(t, f.db, f.blockchainID, "live:tron:canonical:v1", position)
}

func (f adoptionFixture) buryChain(t *testing.T, blocks int64) {
	t.Helper()
	testutil.BuryCheckpointBlock(t, f.db, f.blockchainID, "live:tron:canonical:v1", blocks)
}

func (f adoptionFixture) waitForClock(t *testing.T, expiration time.Time) {
	t.Helper()
	deadline := time.Now().Add(90 * time.Second)
	for {
		var now time.Time
		if err := f.db.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
			t.Fatalf("read the database time: %v", err)
		}
		if now.After(expiration) {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("expiration %s did not pass", expiration)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Differs only in the last digit, so no prefix or length check can tell it from the real one.
func neighbouringHash(t *testing.T, hash string) string {
	t.Helper()
	if !chainhash.ValidTransaction(chainhash.Tron, hash) {
		t.Fatalf("hash %q is not a canonical Tron transaction id", hash)
	}
	if strings.HasSuffix(hash, "0") {
		return hash[:len(hash)-1] + "1"
	}
	return hash[:len(hash)-1] + "0"
}

func TestLandedAmbiguousSendIsAdoptedByExactHash(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, 2*time.Second)

	decoy := neighbouringHash(t, prepared.TxHash)
	fixture.seedDetectedTransaction(t, decoy)
	if _, err := fixture.store.AdoptLandedTransaction(
		context.Background(), fixture.networks(),
	); !errors.Is(err, ErrNothingLanded) {
		t.Fatalf("adoption against a foreign transaction = %v, want ErrNothingLanded", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'signing'
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("a transaction this withdrawal never signed was adopted")
	}

	// The fee is well below the held ceiling, so a posting of the wrong value cannot pass.
	const actualFeeSun = int64(420_000)
	fixture.observeInclusion(t, prepared.TxHash, actualFeeSun)

	adopted, err := fixture.store.AdoptLandedTransaction(
		context.Background(), fixture.networks())
	if err != nil {
		t.Fatalf("adopt the landed Tron transaction: %v", err)
	}
	if adopted.WithdrawalID != fixture.withdrawalID || adopted.TxHash != prepared.TxHash {
		t.Fatalf("adopted = %#v, want the withdrawal and hash that were signed", adopted)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'broadcast' AND tx_hash = ?
		   AND broadcast_at IS NOT NULL AND lease_owner IS NULL
	`, fixture.withdrawalID, prepared.TxHash); got != 1 {
		t.Fatal("adoption did not put the withdrawal on the settlement path")
	}

	if err := fixture.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle the adopted withdrawal: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'confirmed' AND tx_hash = ?
	`, fixture.withdrawalID, prepared.TxHash); got != 1 {
		t.Fatal("the adopted withdrawal did not settle on the hash it signed")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, fixture.withdrawalID); got != 0 {
		t.Fatalf("active holds = %d after settlement, want none", got)
	}
	var postedFee decimal.Decimal
	if err := fixture.db.Raw(`
		SELECT amount FROM ledger_postings
		 WHERE withdrawal_id = ? AND role = 'network_fee'
	`, fixture.withdrawalID).Row().Scan(&postedFee); err != nil {
		t.Fatalf("read the fee posting: %v", err)
	}
	if want := decimal.NewFromInt(actualFeeSun).Shift(-6); !postedFee.Equal(want) {
		t.Fatalf("posted fee %s, want the fee actually charged %s", postedFee, want)
	}
}

// The window is still open: a landing is adopted on evidence, not on expiry.
func TestRecoveryLoopAdoptsWhatItFinds(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, time.Minute)
	fixture.observeInclusion(t, prepared.TxHash, 420_000)

	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("run one recovery cycle: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'broadcast' AND tx_hash = ?
	`, fixture.withdrawalID, prepared.TxHash); got != 1 {
		t.Fatal("the recovery loop left a landed transaction stranded in signing")
	}
}

func TestRevertedTransactionIsNotAdopted(t *testing.T) {
	t.Parallel()
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, time.Minute)

	mustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, state, effective_policy_id,
			effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, reverted_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, 'reverted', ?, 1, 20, 0, 20, 0, now(),
			now(), false, now(), now())`,
		uuid.New(), fixture.blockchainID, prepared.TxHash, fixture.confirmationPolicyID(t))

	if _, err := fixture.store.AdoptLandedTransaction(
		context.Background(), fixture.networks(),
	); !errors.Is(err, ErrNothingLanded) {
		t.Fatalf("adoption of a reverted transaction = %v, want ErrNothingLanded", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'signing'
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("a reverted transaction was adopted as a landing")
	}
}

func TestClosedWindowWithoutInclusionRequeues(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, 2*time.Second)
	fixture.waitForExpiry(t, prepared.Expiration)

	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recover the expired Tron withdrawal: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'queued' AND lease_owner IS NULL
		   AND tx_hash IS NULL AND last_error = 'expired_without_inclusion'
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("a transaction that can never be included was not requeued")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'released'
		   AND release_reason_code = 'expired_without_inclusion'
	`, fixture.withdrawalID); got != 2 {
		t.Fatalf("released reservations = %d, want both", got)
	}
}

func TestOpenWindowWithoutInclusionStaysParked(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, time.Minute)

	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("recovery inside the window: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'signing' AND tx_hash IS NULL
		   AND lease_owner = 'tron-worker' AND last_error IS NULL
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("a transaction that can still be included was not left parked")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, fixture.withdrawalID); got != 2 {
		t.Fatalf("active reservations = %d, want both untouched", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM signed_transaction_intents WHERE withdrawal_id = ?
	`, fixture.withdrawalID); got != 1 {
		t.Fatalf("Tron intents = %d, want only the one that is still live", got)
	}
	var liveHash string
	if err := fixture.db.Raw(`
		SELECT tx_hash FROM signed_transaction_intents WHERE withdrawal_id = ?
	`, fixture.withdrawalID).Row().Scan(&liveHash); err != nil {
		t.Fatalf("read the live intent: %v", err)
	}
	if liveHash != prepared.TxHash {
		t.Fatalf("live intent hash = %s, want the one that was signed %s",
			liveHash, prepared.TxHash)
	}
}

// Safe to requeue: an expired Tron transaction can never be included, even if the reorg reverses.
func TestARevertedTransactionStopsStrandingTheWithdrawal(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, 2*time.Second)

	mustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, state, effective_policy_id,
			effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, reverted_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, 'reverted', ?, 1, 20, 0, 20, 0, now(),
			now(), false, now(), now())`,
		uuid.New(), fixture.blockchainID, prepared.TxHash, fixture.confirmationPolicyID(t))

	fixture.waitForExpiry(t, prepared.Expiration)

	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("a reverted transaction past its window must free the withdrawal: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'queued'
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("the withdrawal is still stranded after its transaction was reverted")
	}
}

func TestACrashBeforeBroadcastDoesNotStrandTheWithdrawal(t *testing.T) {
	fixture := newAdoptionFixture(t)

	// Must lapse on its own: the schema refuses shortening a running lease.
	execution, err := fixture.store.Claim(
		context.Background(), "tron-worker-that-dies", fixture.networks(), 2*time.Second)
	if err != nil {
		t.Fatalf("claim: %v", err)
	}
	reference := make([]byte, 32)
	for index := range reference {
		reference[index] = byte(index + 1)
	}
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, SigningRequest{
			Reference:       ReferenceBlock{Number: 1, ID: reference},
			ExpirationAfter: 2 * time.Second,
			MaximumFeeSun:   big.NewInt(1_100_000),
			ProviderID:      "tron-node",
		})
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	// The crash is the absence of a Broadcast call: the attempt stays started.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM outbound_broadcast_attempts
		 WHERE withdrawal_id = ? AND status = 'started'
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("the fixture did not leave an open attempt, so this proves nothing")
	}
	fixture.waitForExpiry(t, prepared.Expiration)

	if err := fixture.worker(t).RecoverExpired(context.Background()); err != nil {
		t.Fatalf("an orphaned attempt must not block recovery: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'queued'
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("the withdrawal is still stranded behind a dead worker's attempt")
	}
}
