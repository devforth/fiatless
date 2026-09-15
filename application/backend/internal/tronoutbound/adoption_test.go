package tronoutbound

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fiatless/pkg/chainhash"
	"fmt"
	"math/big"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	tronaddress "fiatless/pkg/blockchains/tron/address"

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

var adoptionProjectID = uuid.MustParse("00000000-0000-0000-0000-000000000001")

type adoptionFixture struct {
	db           *gorm.DB
	store        *Store
	signer       *adoptionSigner
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
}

// adoptionSigner is a real secp256k1 key: the builder verifies that the
// signature recovers to the expected sender, so a stub would not exercise it.
type adoptionSigner struct {
	key     *ecdsa.PrivateKey
	address string
}

func (s *adoptionSigner) Address() string { return s.address }

func (s *adoptionSigner) Sign(digest []byte) ([]byte, error) {
	return crypto.Sign(digest, s.key)
}

func newAdoptionFixture(t *testing.T) adoptionFixture {
	t.Helper()
	return newAdoptionFixtureFor(t, "")
}

// newAdoptionFixtureFor seeds the withdrawal to destinationAddress; "" picks a
// valid, unremarkable one. The column is immutable once the row exists, so a
// test that needs a particular destination has to ask for it here.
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
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Tronix', 'TRX', true)`, coinID, "trx-"+suffix)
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
		INSERT INTO project_asset_accounts (
			id, project_id, blockchain_id, chain_asset_id, status, metadata
		) VALUES (?, ?, ?, ?, 'active', '{"tron_adoption_test":true}'::jsonb)`,
		accountID, adoptionProjectID, blockchainID, assetID)

	auditID := uuid.New()
	mustExec(t, db, `
		INSERT INTO audit_events (
			id, project_id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at
		) VALUES (?, ?, 'system', 'tron-adoption-test', 'tron.balance.seed',
			'project_asset_account', ?, '{}'::jsonb, now(), now())`,
		auditID, adoptionProjectID, accountID.String())
	mustExec(t, db, `
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, project_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, ?, 'credit', 100::numeric, '100', 'adjustment',
			'operator_adjustment', ?, 'tron-adoption-test', now(), now())`,
		uuid.New(), accountID, adoptionProjectID, blockchainID, assetID, auditID)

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
			id, project_id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, 'treasury', 2.5, '2.5', 'address', ?,
			'normal', 'queued', now(), 'tron-adoption-test', now(), now())`,
		withdrawalID, adoptionProjectID, blockchainID, assetID, destinationAddress)

	// Migration 31's spend gate refuses a reservation without a healthy canonical
	// checkpoint, so signing is unreachable until one exists.
	blockID := uuid.New()
	mustExec(t, db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, 'tron-block-1', 'tron-block-0', now(),
			'canonical', 'finalized', now(), now())`, blockID, blockchainID)
	mustExec(t, db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id,
			last_block_hash, allowlist_revision, version, observed_position,
			observed_hash, node_heads_observed_at, last_successful_scan_at,
			scanner_stale, scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:tron:canonical:v1', 2, ?, 'tron-block-1', 1, 1, 1,
			'tron-block-1', now(), now(), false, 0, now(), now())`,
		uuid.New(), blockchainID, blockID)

	store, err := NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return adoptionFixture{
		db: db, store: store, signer: signer, blockchainID: blockchainID,
		assetID: assetID, withdrawalID: withdrawalID,
	}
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

// signAmbiguously runs the whole lane up to a send whose outcome is unknown:
// the transaction may or may not be on the network, and the withdrawal is left
// in signing because nothing may be concluded yet.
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

// workerWith builds the lane's worker over a caller-chosen node, which is how a
// test makes the network misbehave in one specific way.
func (f adoptionFixture) workerWith(t *testing.T, node Node) *Worker {
	t.Helper()
	worker, err := NewWorker(f.store, node, f.signer, WorkerConfig{
		Owner: "tron-recovery", NetworkIDs: f.networks(),
		LeaseDuration: 2 * time.Minute, ExpirationWindow: time.Minute,
		MaximumFeeSun: big.NewInt(1_100_000), RetryDelay: 0,
		ProviderID: "tron-node",
	})
	if err != nil {
		t.Fatalf("build the recovery worker: %v", err)
	}
	return worker
}

// seedDetectedTransaction records a transaction the scanner saw but has not yet
// confirmed. Used with a hash that is NOT the signed one, it is what proves
// adoption matches the exact intent hash rather than any traffic on the network.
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
			effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, 'detected', ?, 1, 'tron-block-1', ?, 1, 'count',
			20, 0, 20, 0, now(), false, now(), now())`,
		uuid.New(), f.blockchainID, txHash, blockID, f.confirmationPolicyID(t))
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

// observeInclusion ingests the confirmed transaction the signed intent named,
// with the fee effect Tron actually emits. Migration 45's settlement validator
// requires that effect on this family, so a settlement cannot be exercised
// without it.
func (f adoptionFixture) observeInclusion(t *testing.T, txHash string, feeSun int64) {
	t.Helper()
	f.observeOutcome(t, txHash, feeSun, true)
}

// observeOutcome is observeInclusion with the RECEIPT left open. succeeded=false
// is a contractRet of REVERT or OUT_OF_ENERGY: included, charged, delivered
// nothing. The fee event is seeded either way because the decoder emits it
// whenever the fee is positive, which on a failure it always is.
func (f adoptionFixture) observeOutcome(
	t *testing.T, txHash string, feeSun int64, succeeded bool,
) {
	t.Helper()
	blockHash := "0x" + strings.Repeat("5b", 32)
	blockID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 42, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, blockHash, "0x"+strings.Repeat("5c", 32))

	// The snapshot must match the EFFECTIVE policy, not a convenient constant: a
	// trigger compares them and refuses a transaction whose recorded requirement
	// differs from the policy version it names.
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
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 42, ?, 'confirmed', ?, ?, ?::numeric, ?,
			?, ?, 'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, blockID, blockHash, succeeded,
		f.signer.Address(), feeDisplay, strconv.FormatInt(feeSun, 10), policyID,
		version, required, required)

	if feeSun == 0 {
		// Free, as a transfer paid by staked bandwidth is: the fee is known at
		// zero and no fee event exists, exactly as the decoder writes it.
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

// waitForExpiry moves the world past the signed expiration: the database clock
// passes it, and the scanner commits a canonical block past it. The proofs read
// the block; the clock is what makes that block honest.
func (f adoptionFixture) waitForExpiry(t *testing.T, expiration time.Time) {
	t.Helper()
	f.waitForClock(t, expiration)
	f.ingestPastExpiry(t)
}

// ingestPastExpiry commits the next position as a canonical block stamped with
// the database clock and points the checkpoint at it, the way the scanner does.
func (f adoptionFixture) ingestPastExpiry(t *testing.T) {
	t.Helper()
	var now time.Time
	if err := f.db.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		t.Fatalf("read the database time: %v", err)
	}
	f.ingestBlockAt(t, now)
}

// ingestBlockAt commits the next position as a canonical block with exactly
// this block_time and points the checkpoint at it.
func (f adoptionFixture) ingestBlockAt(t *testing.T, blockTime time.Time) {
	t.Helper()
	position := f.scalar(t, `
		SELECT next_position FROM chain_sync_checkpoints
		 WHERE blockchain_id = ? AND stream = 'live:tron:canonical:v1'`, f.blockchainID)
	blockID := uuid.New()
	blockHash := fmt.Sprintf("tron-block-%d", position)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, position, blockHash, fmt.Sprintf("tron-block-%d", position-1), blockTime)
	mustExec(t, f.db, `
		UPDATE chain_sync_checkpoints
		   SET version = version + 1, next_position = ?, last_block_id = ?,
		       last_block_hash = ?, observed_position = ?, observed_hash = ?,
		       node_heads_observed_at = now(), last_successful_scan_at = now(),
		       updated_at = now()
		 WHERE blockchain_id = ? AND stream = 'live:tron:canonical:v1'`,
		position+1, blockID, blockHash, position, blockHash, f.blockchainID)
}

// waitForClock waits for the database clock alone to pass the expiration.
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

// neighbouringHash is the signed hash with its final digit changed: a different
// transaction, and one that no prefix, length or "some transaction landed" test
// could tell apart from the real one.
func neighbouringHash(t *testing.T, hash string) string {
	t.Helper()
	// Bare lowercase hex, Tron's own spelling; pkg/chainhash is what decides it.
	if !chainhash.ValidTransaction(chainhash.Tron, hash) {
		t.Fatalf("hash %q is not a canonical Tron transaction id", hash)
	}
	if strings.HasSuffix(hash, "0") {
		return hash[:len(hash)-1] + "1"
	}
	return hash[:len(hash)-1] + "0"
}

// TestLandedAmbiguousSendIsAdoptedByExactHash is the strand this lane existed
// with. An ambiguous send whose transaction actually propagated left the
// withdrawal in signing forever: settlement looks only at broadcast and
// confirming, and the expiry proof refuses to requeue a transaction that reached
// the chain. Both holds stayed active, so the customer's money was frozen and the
// project's spendable balance stayed reduced until a human intervened.
func TestLandedAmbiguousSendIsAdoptedByExactHash(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, 2*time.Second)

	// A different transaction on the same network is not this withdrawal's.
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

	// The scanner then finds the transaction that WAS signed. The fee it cost is
	// well below the ceiling that was held, so the two cannot be confused.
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

	// And the normal settlement path takes it from there, unchanged.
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
		SELECT amount FROM project_asset_postings
		 WHERE withdrawal_id = ? AND role = 'network_fee'
	`, fixture.withdrawalID).Row().Scan(&postedFee); err != nil {
		t.Fatalf("read the fee posting: %v", err)
	}
	if want := decimal.NewFromInt(actualFeeSun).Shift(-6); !postedFee.Equal(want) {
		t.Fatalf("posted fee %s, want the fee actually charged %s", postedFee, want)
	}
}

// TestRecoveryLoopAdoptsWhatItFinds is the wiring. An adoption no loop calls is
// an adoption that never happens, and the withdrawal would sit in signing exactly
// as it did before. The window here is still OPEN, which also pins that a landing
// is adopted on the evidence itself rather than on the expiry that only ever
// proves the opposite.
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

// TestRevertedTransactionIsNotAdopted pins the one landing that is not one.
// Migration 32 treats a reverted transaction as never having reached the chain —
// it is what admits a re-signing — and adopting one would move the withdrawal to
// broadcast, where settlement waits for a confirmation that will never come and
// the recovery loop no longer looks.
func TestRevertedTransactionIsNotAdopted(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, time.Minute)

	mustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, state, effective_policy_id,
			effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, reverted_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, 'reverted', ?, 1, 'count', 20, 0, 20, 0, now(),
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

// TestClosedWindowWithoutInclusionRequeues proves adoption did not displace the
// other ending. Once the expiration passes with nothing on chain, the transaction
// can never be included, so the holds release and the withdrawal is signed again.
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

// TestOpenWindowWithoutInclusionStaysParked is the case that must do nothing. The
// transaction can still be included, so requeueing it would put a second signed
// transfer on a chain that has no nonce to stop them both landing — and the
// database would refuse the second signing anyway, correctly.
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
	// Nothing may re-sign inside the window: a second signed transaction would be
	// individually valid and could be included alongside the first.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM tron_transaction_intents WHERE withdrawal_id = ?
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

// TestARevertedTransactionStopsStrandingTheWithdrawal.
//
// Adoption correctly refuses a reverted transaction — it is not on the chain,
// so there is nothing to adopt. But the OTHER ending refused it too: the
// dead-transaction proof treated any chain_transactions row carrying the hash
// as inclusion, reverted or not, so once the scanner had seen and then dropped
// the transaction, nothing could move the withdrawal again. It sat in `signing`
// with its holds active, forever.
//
// Requeueing is safe here for one reason: this arm already requires the
// ref-block window to have CLOSED, and an expired Tron transaction can never be
// included again even if the reorg that dropped it reverses. Migration 32's
// insert guard has always permitted the re-sign in exactly this case.
func TestARevertedTransactionStopsStrandingTheWithdrawal(t *testing.T) {
	fixture := newAdoptionFixture(t)
	prepared := fixture.signAmbiguously(t, 2*time.Second)

	mustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, state, effective_policy_id,
			effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, reverted_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, 'reverted', ?, 1, 'count', 20, 0, 20, 0, now(),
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

// TestACrashBeforeBroadcastDoesNotStrandTheWithdrawal.
//
// A process that dies between PrepareSignedTransaction and Broadcast leaves its
// broadcast attempt `started`, and nothing in the lane ever closes an orphaned
// attempt. Both endings tested "is anything in flight?" as "does a started
// attempt exist?", so that corpse blocked adoption AND expiry recovery
// permanently — the withdrawal stayed in `signing` with its holds active.
//
// An attempt is in flight only while a worker still holds the lease to finish
// it, which is what the predicates ask now.
func TestACrashBeforeBroadcastDoesNotStrandTheWithdrawal(t *testing.T) {
	fixture := newAdoptionFixture(t)

	// A lease short enough to lapse inside the test; the schema refuses to
	// shorten one after the fact, so it has to be claimed this way.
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
