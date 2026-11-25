package repositories_test

import (
	"context"
	"crypto/ecdsa"
	"errors"
	"fiatless/pkg/chainhash"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/provisioning"
	chaintron "fiatless/internal/chainsync/tron"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/internal/tronoutbound"
	tronaddress "fiatless/pkg/blockchains/tron/address"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

type tronOutboundFixture struct {
	db           *gorm.DB
	store        *tronoutbound.Store
	signer       *tronTestSigner
	blockchainID uuid.UUID
	assetID      uuid.UUID
	withdrawalID uuid.UUID
	accountID    uuid.UUID
}

// A real key: the builder checks the signature recovers to the sender, which a stub would skip.
type tronTestSigner struct {
	key     *ecdsa.PrivateKey
	address string
}

func newTronTestSigner(t *testing.T) *tronTestSigner {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatal(err)
	}
	parsed, err := tronaddress.NewTronAddressFromPrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return &tronTestSigner{key: key, address: parsed.String()}
}

func (s *tronTestSigner) Address() string { return s.address }

func (s *tronTestSigner) Sign(digest []byte) ([]byte, error) {
	return crypto.Sign(digest, s.key)
}

func tronTestAddress(t *testing.T, seed byte) string {
	t.Helper()
	raw := make([]byte, 21)
	raw[0] = 0x41
	raw[20] = seed
	parsed, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	return parsed.String()
}

func seedTronOutboundFixture(t *testing.T) tronOutboundFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	signer := newTronTestSigner(t)

	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	decimals := 6
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")
	accountID, withdrawalID := uuid.New(), uuid.New()

	if err := db.Exec(`
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Tronix', 'TRX', true)
	`, coinID, "trx-"+suffix).Error; err != nil {
		t.Fatalf("seed coin: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)
	`, chainID, "tron-"+suffix, coinID).Error; err != nil {
		t.Fatalf("seed chain: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Tron outbound test', 'TRX', ?)
	`, blockchainID, chainID, string(models.TronTestnetNile)).Error; err != nil {
		t.Fatalf("seed blockchain: %v", err)
	}

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0xcd8690dc",
		NativeDecimals: decimals, RequiredConfirmations: 20,
		ProvisioningReason: "tron outbound test", VerificationSource: "test",
	}}, "tron-outbound-test"); err != nil {
		t.Fatalf("provision canonical Tron configuration: %v", err)
	}

	if err := db.Exec(`
		INSERT INTO chain_signer_bindings (
			blockchain_id, signer_profile, derivation_scheme, coin_type,
			main_address, main_derivation_path, activated_at,
			created_by, change_reason, created_at
		) VALUES (?, 'tron-local', 'bip44', 195, ?, ?, now(),
			'tron-outbound-test', 'test binding', now())
	`, blockchainID, signer.Address(), "m/44'/195'/0'/0/0").Error; err != nil {
		t.Fatalf("seed signer binding: %v", err)
	}

	if err := db.Exec(`
		INSERT INTO project_asset_accounts (
			id, blockchain_id, chain_asset_id, status, metadata
		) VALUES (?, ?, ?, 'active', '{"tron_outbound_test":true}'::jsonb)
	`, accountID, blockchainID, assetID).Error; err != nil {
		t.Fatalf("seed project asset account: %v", err)
	}
	fundTronAccount(t, db, accountID, blockchainID, assetID, "100")

	if err := db.Exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, allowlist_revision,
			source, amount, raw_amount, destination_type, destination_address,
			fee_policy, status, next_attempt_at, requested_by, created_at, updated_at
		) VALUES (?, ?, ?, 1, 'treasury', 2.5, '2.5', 'address', ?,
			'normal', 'queued', now(), 'tron-outbound-test', now(), now())
	`, withdrawalID, blockchainID, assetID,
		tronTestAddress(t, 0x22)).Error; err != nil {
		t.Fatalf("seed withdrawal: %v", err)
	}

	seedTronCheckpoint(t, db, blockchainID)

	store, err := tronoutbound.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return tronOutboundFixture{
		db: db, store: store, signer: signer, blockchainID: blockchainID,
		assetID: assetID, withdrawalID: withdrawalID, accountID: accountID,
	}
}

func fundTronAccount(
	t *testing.T,
	db *gorm.DB,
	accountID, blockchainID, assetID uuid.UUID,
	amount string,
) {
	t.Helper()
	auditID := uuid.New()
	if err := db.Exec(`
		INSERT INTO audit_events (
			id, actor_type, actor_id, action, target_type, target_id,
			metadata, occurred_at, created_at
		) VALUES (?, 'system', 'tron-outbound-test', 'tron.balance.seed',
			'project_asset_account', ?, '{}'::jsonb, now(), now())
	`, auditID, accountID.String()).Error; err != nil {
		t.Fatalf("seed audit event: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO project_asset_postings (
			id, project_asset_account_id, blockchain_id, chain_asset_id,
			direction, amount, raw_amount, role, source_type, audit_event_id,
			created_by, effective_at, created_at
		) VALUES (?, ?, ?, ?, 'credit', ?::numeric, ?, 'adjustment',
			'operator_adjustment', ?, 'tron-outbound-test', now(), now())
	`, uuid.New(), accountID, blockchainID, assetID,
		amount, amount, auditID).Error; err != nil {
		t.Fatalf("seed funding posting: %v", err)
	}
}

func seedTronCheckpoint(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) {
	t.Helper()
	blockID := uuid.New()
	if err := db.Exec(`
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 1, 'tron-block-1', 'tron-block-0', now(),
			'canonical', 'finalized', now(), now())
	`, blockID, blockchainID).Error; err != nil {
		t.Fatalf("seed canonical block: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id,
			last_block_hash, allowlist_revision, version, observed_position,
			observed_hash, node_heads_observed_at, last_successful_scan_at,
			scanner_stale, scanner_lag, created_at, updated_at
		) VALUES (?, ?, 'live:tron:canonical:v1', 2, ?, 'tron-block-1', 1, 1, 1,
			'tron-block-1', now(), now(), false, 0, now(), now())
	`, uuid.New(), blockchainID, blockID).Error; err != nil {
		t.Fatalf("seed canonical checkpoint: %v", err)
	}
}

func (f tronOutboundFixture) signingRequest() tronoutbound.SigningRequest {
	reference := make([]byte, 32)
	for index := range reference {
		reference[index] = byte(index + 1)
	}
	return tronoutbound.SigningRequest{
		Reference:       tronoutbound.ReferenceBlock{Number: 1, ID: reference},
		ExpirationAfter: 2 * time.Second,
		MaximumFeeSun:   big.NewInt(1_100_000),
		ProviderID:      "tron-node",
	}
}

func (f tronOutboundFixture) claim(t *testing.T) *tronoutbound.Execution {
	t.Helper()
	execution, err := f.store.Claim(
		context.Background(), "tron-worker",
		[]uuid.UUID{f.blockchainID}, time.Minute)
	if err != nil {
		t.Fatalf("claim Tron withdrawal: %v", err)
	}
	return execution
}

func (f tronOutboundFixture) scalar(t *testing.T, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := f.db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return count
}

func TestTronPreparePersistsExactlyOneSignedTransaction(t *testing.T) {
	t.Parallel()
	fixture := seedTronOutboundFixture(t)
	execution := fixture.claim(t)

	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, fixture.signingRequest())
	if err != nil {
		t.Fatalf("prepare signed Tron transaction: %v", err)
	}
	if !chainhash.ValidTransaction(chainhash.Tron, prepared.TxHash) {
		t.Fatalf("transaction hash = %q, not a canonical Tron hash", prepared.TxHash)
	}
	if len(prepared.SignedTransactionBytes()) == 0 {
		t.Fatal("prepared transaction carries no signed bytes")
	}

	if got := fixture.scalar(t, `
		SELECT count(*) FROM signed_transaction_intents
		 WHERE withdrawal_id = ? AND protocol = 'tron'
		   AND evm_nonce_allocation_id IS NULL
	`, fixture.withdrawalID); got != 1 {
		t.Fatalf("signed intents = %d, want exactly 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM tron_transaction_intents
		 WHERE withdrawal_id = ? AND expiration > transaction_timestamp
		   AND contract_address IS NULL
	`, fixture.withdrawalID); got != 1 {
		t.Fatalf("Tron replay parameters = %d, want exactly 1", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, fixture.withdrawalID); got != 2 {
		t.Fatalf("active reservations = %d, want principal and network fee", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM outbound_broadcast_attempts
		 WHERE withdrawal_id = ? AND status = 'started' AND attempt_number = 1
	`, fixture.withdrawalID); got != 1 {
		t.Fatalf("started attempts = %d, want exactly 1", got)
	}
}

// Tron has no nonce: nothing on chain stops two signed transactions from both landing.
func TestTronRefusesASecondLiveSigning(t *testing.T) {
	t.Parallel()
	fixture := seedTronOutboundFixture(t)
	execution := fixture.claim(t)
	if _, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer,
		fixture.signingRequest()); err != nil {
		t.Fatalf("first signing: %v", err)
	}

	secondIntent := uuid.New()
	if err := fixture.db.Exec(`
		INSERT INTO signed_transaction_intents (
			id, withdrawal_id, blockchain_id, chain_asset_id,
			signing_generation, withdrawal_fencing_token, protocol,
			protocol_identity, tx_hash, signed_transaction_bytes,
			signed_transaction_sha256, serializer, signer_key_reference,
			signer_key_version, signed_by, signed_at
		) VALUES (?, ?, ?, ?, ?, ?, 'tron', '{}'::jsonb, ?, ?, ?,
			'tron-protobuf-v1', ?, 'local-signer-v1', ?, now())
	`, secondIntent, fixture.withdrawalID,
		fixture.blockchainID, fixture.assetID, execution.Lease.AttemptCount+1,
		execution.Lease.FencingToken, "0x"+strings.Repeat("b", 64),
		[]byte("second-signed-bytes"), make([]byte, 32),
		"local-chain-signer-binding-v1:"+fixture.blockchainID.String(),
		execution.Lease.Owner).Error; err != nil {
		t.Fatalf("seed second signed intent: %v", err)
	}

	err := fixture.db.Exec(`
		INSERT INTO tron_transaction_intents (
			signed_transaction_intent_id, withdrawal_id, blockchain_id,
			ref_block_number, ref_block_bytes, ref_block_hash,
			transaction_timestamp, expiration, fee_limit_sun,
			source_address, destination_address, amount_sun
		) VALUES (?, ?, ?, 1, '\x0102'::bytea, '\x0102030405060708'::bytea,
			now(), now() + interval '1 minute', 0, ?, ?, 1)
	`, secondIntent, fixture.withdrawalID,
		fixture.blockchainID, fixture.signer.Address(),
		tronTestAddress(t, 0x33)).Error
	if err == nil {
		t.Fatal("a second Tron transaction was accepted while the first was still live")
	}
	if !strings.Contains(err.Error(), "can still be included") {
		t.Fatalf("second signing error = %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM tron_transaction_intents WHERE withdrawal_id = ?
	`, fixture.withdrawalID); got != 1 {
		t.Fatalf("Tron intents = %d, want exactly 1", got)
	}
}

func TestTronExpiredTransactionBecomesAProvenNonSend(t *testing.T) {
	t.Parallel()
	fixture := seedTronOutboundFixture(t)
	execution := fixture.claim(t)
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, fixture.signingRequest())
	if err != nil {
		t.Fatalf("prepare signed Tron transaction: %v", err)
	}

	outcome, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return "", "", errors.New("connection reset")
		})
	if err != nil {
		t.Fatalf("record ambiguous broadcast: %v", err)
	}
	if outcome != tronoutbound.SendAmbiguous {
		t.Fatalf("outcome = %s, want ambiguous", outcome)
	}

	if _, err := fixture.store.ResolveExpiredTransaction(
		context.Background(), execution.Lease, time.Second, agreeingTronscan{},
	); !errors.Is(err, tronoutbound.ErrStillLive) {
		t.Fatalf("resolving inside the window = %v, want ErrStillLive", err)
	}

	if err := fixture.db.Exec(`
		UPDATE tron_transaction_intents
		   SET expiration = expiration
		 WHERE withdrawal_id = ?
	`, fixture.withdrawalID).Error; postgresCode(err) != "55000" ||
		!strings.Contains(err.Error(), "Tron transaction intents are immutable") {
		t.Fatalf("Tron replay parameters are mutable: %v", err)
	}
	expireTronTransaction(t, fixture)

	dead, err := fixture.store.ResolveExpiredTransaction(
		context.Background(), execution.Lease, 0, agreeingTronscan{})
	if err != nil {
		t.Fatalf("resolve expired Tron transaction: %v", err)
	}
	if dead.TxHash != prepared.TxHash {
		t.Fatalf("resolved hash = %s, want %s", dead.TxHash, prepared.TxHash)
	}

	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'released'
		   AND release_reason_code = 'expired_without_inclusion'
	`, fixture.withdrawalID); got != 2 {
		t.Fatalf("released reservations = %d, want both", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'queued' AND lease_owner IS NULL
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("expired withdrawal was not requeued for a fresh signing")
	}

	retried := fixture.claim(t)
	if _, err := fixture.store.PrepareSignedTransaction(
		context.Background(), retried.Lease, fixture.signer,
		fixture.signingRequest()); err != nil {
		t.Fatalf("re-signing after a proven non-send: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM tron_transaction_intents WHERE withdrawal_id = ?
	`, fixture.withdrawalID); got != 2 {
		t.Fatalf("Tron intents = %d, want the dead one and its replacement", got)
	}
}

// Expiry alone proves nothing: a transaction can land right up to its expiration.
func TestTronExpiredButLandedTransactionIsNotResolved(t *testing.T) {
	t.Parallel()
	fixture := seedTronOutboundFixture(t)
	execution := fixture.claim(t)
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, fixture.signingRequest())
	if err != nil {
		t.Fatalf("prepare signed Tron transaction: %v", err)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return tronoutbound.SendAmbiguous, "", nil
		}); err != nil {
		t.Fatalf("record ambiguous broadcast: %v", err)
	}
	expireTronTransaction(t, fixture)

	seedTronLandedTransaction(t, fixture, prepared.TxHash)

	if _, err := fixture.store.ResolveExpiredTransaction(
		context.Background(), execution.Lease, time.Second, agreeingTronscan{},
	); !errors.Is(err, tronoutbound.ErrStillLive) {
		t.Fatalf("resolving a landed transaction = %v, want refusal", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, fixture.withdrawalID); got != 2 {
		t.Fatal("holds were released for a transaction that reached the chain")
	}
}

func TestTronAcceptedSendLeavesSigning(t *testing.T) {
	t.Parallel()
	fixture := seedTronOutboundFixture(t)
	execution := fixture.claim(t)
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, fixture.signingRequest())
	if err != nil {
		t.Fatalf("prepare signed Tron transaction: %v", err)
	}
	outcome, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return tronoutbound.SendAccepted, "node-ref-1", nil
		})
	if err != nil {
		t.Fatalf("record accepted broadcast: %v", err)
	}
	if outcome != tronoutbound.SendAccepted {
		t.Fatalf("outcome = %s", outcome)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'broadcast' AND tx_hash = ?
		   AND lease_owner IS NULL
	`, fixture.withdrawalID, prepared.TxHash); got != 1 {
		t.Fatal("an accepted send did not close the signing window")
	}
	if _, err := fixture.store.Claim(
		context.Background(), "tron-worker",
		[]uuid.UUID{fixture.blockchainID}, time.Minute,
	); !errors.Is(err, tronoutbound.ErrNoWork) {
		t.Fatalf("a broadcast withdrawal was claimable again: %v", err)
	}
}

func TestTronClaimIgnoresNetworksWithoutTheCanonicalRuntime(t *testing.T) {
	t.Parallel()
	fixture := seedTronOutboundFixture(t)
	// Runtime identities are immutable, so ask for a network that never had one.
	unscanned := uuid.New()
	if _, err := fixture.store.Claim(
		context.Background(), "tron-worker",
		[]uuid.UUID{unscanned}, time.Minute,
	); !errors.Is(err, tronoutbound.ErrNoWork) {
		t.Fatalf("claimed a withdrawal on an unscanned network: %v", err)
	}
	if _, err := fixture.store.Claim(
		context.Background(), "tron-worker",
		[]uuid.UUID{fixture.blockchainID}, time.Minute,
	); err != nil {
		t.Fatalf("claim on the provisioned network: %v", err)
	}
}

// The proof reads the newest canonical block_time, so age the expiration behind it with triggers off.
func expireTronTransaction(t *testing.T, fixture tronOutboundFixture) {
	t.Helper()
	testutil.WithTriggersDisabled(t, fixture.db, "tron_transaction_intents", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE tron_transaction_intents
			   SET expiration = GREATEST(transaction_timestamp + interval '1 microsecond',
			                             clock_timestamp() - interval '1 second')
			 WHERE withdrawal_id = ?`, fixture.withdrawalID)
	})
	testutil.MustExec(t, fixture.db, `
		UPDATE chain_blocks
		   SET block_time = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = (SELECT last_block_id FROM chain_sync_checkpoints
		              WHERE blockchain_id = ? AND stream = 'live:tron:canonical:v1')`,
		fixture.blockchainID)
	testutil.BuryCheckpointBlock(t, fixture.db, fixture.blockchainID, "live:tron:canonical:v1",
		chaintron.AbsenceProofDepth)
}

func seedTronLandedTransaction(t *testing.T, fixture tronOutboundFixture, txHash string) {
	t.Helper()
	var blockID uuid.UUID
	var row struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := fixture.db.Raw(`
		SELECT id FROM chain_blocks WHERE blockchain_id = ? ORDER BY position LIMIT 1
	`, fixture.blockchainID).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	blockID = row.ID
	if err := fixture.db.Exec(`
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, state, inclusion_block_id,
			inclusion_position, inclusion_block_hash, effective_policy_id,
			effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, 'detected', ?, 1, 'tron-block-1', ?, 1, 'count',
			20, 0, 20, 0, now(), false, now(), now())
	`, uuid.New(), fixture.blockchainID, txHash, blockID,
		tronConfirmationPolicyID(t, fixture)).Error; err != nil {
		t.Fatalf("seed landed transaction: %v", err)
	}
}

func tronConfirmationPolicyID(t *testing.T, fixture tronOutboundFixture) uuid.UUID {
	t.Helper()
	var row struct {
		ID uuid.UUID `gorm:"column:policy_id"`
	}
	if err := fixture.db.Raw(`
		SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?
	`, fixture.blockchainID).Scan(&row).Error; err != nil {
		t.Fatalf("load confirmation policy head: %v", err)
	}
	return row.ID
}

// Recovery runs on a timer without the lease, so its filter alone keeps it off a send in flight.
func TestTronRecoveryWaitsForTheProof(t *testing.T) {
	t.Parallel()
	fixture := seedTronOutboundFixture(t)
	execution := fixture.claim(t)
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, fixture.signingRequest())
	if err != nil {
		t.Fatalf("prepare signed Tron transaction: %v", err)
	}
	networks := []uuid.UUID{fixture.blockchainID}

	if _, err := fixture.store.RecoverNext(
		context.Background(), "recovery", networks, 0, agreeingTronscan{},
	); !errors.Is(err, tronoutbound.ErrStillLive) {
		t.Fatalf("recovery during a started attempt = %v, want ErrStillLive", err)
	}

	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return "", "", errors.New("connection reset")
		}); err != nil {
		t.Fatalf("record ambiguous broadcast: %v", err)
	}

	if _, err := fixture.store.RecoverNext(
		context.Background(), "recovery", networks, 0, agreeingTronscan{},
	); !errors.Is(err, tronoutbound.ErrStillLive) {
		t.Fatalf("recovery inside the expiration window = %v, want ErrStillLive", err)
	}

	expireTronTransaction(t, fixture)

	dead, err := fixture.store.RecoverNext(
		context.Background(), "recovery", networks, 0, agreeingTronscan{})
	if err != nil {
		t.Fatalf("recover a provably dead transaction: %v", err)
	}
	if dead.WithdrawalID != fixture.withdrawalID || dead.TxHash != prepared.TxHash {
		t.Fatalf("dead = %#v", dead)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'released'
		   AND release_reason_code = 'expired_without_inclusion'
		   AND released_by = 'recovery'
	`, fixture.withdrawalID); got != 2 {
		t.Fatalf("released reservations = %d, want both", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawals
		 WHERE id = ? AND status = 'queued' AND lease_owner IS NULL
	`, fixture.withdrawalID); got != 1 {
		t.Fatal("recovered withdrawal was not requeued")
	}

	if _, err := fixture.store.RecoverNext(
		context.Background(), "recovery", networks, 0, agreeingTronscan{},
	); !errors.Is(err, tronoutbound.ErrStillLive) {
		t.Fatalf("second recovery pass = %v, want ErrStillLive", err)
	}
}

func TestTronRecoveryIgnoresOtherNetworks(t *testing.T) {
	t.Parallel()
	fixture := seedTronOutboundFixture(t)
	execution := fixture.claim(t)
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, fixture.signingRequest())
	if err != nil {
		t.Fatalf("prepare signed Tron transaction: %v", err)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return "", "", errors.New("connection reset")
		}); err != nil {
		t.Fatalf("record ambiguous broadcast: %v", err)
	}
	expireTronTransaction(t, fixture)

	if _, err := fixture.store.RecoverNext(
		context.Background(), "recovery", []uuid.UUID{uuid.New()}, 0, agreeingTronscan{},
	); !errors.Is(err, tronoutbound.ErrStillLive) {
		t.Fatalf("recovery on a foreign network = %v, want ErrStillLive", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, fixture.withdrawalID); got != 2 {
		t.Fatalf("active reservations = %d, want both untouched", got)
	}
}

// Includes the payer's fee effect, which Tron emits and the settlement validator requires.
func (f tronOutboundFixture) observeTronInclusion(
	t *testing.T, txHash string, feeSun int64,
) uuid.UUID {
	t.Helper()
	blockHash := "0x" + strings.Repeat("5b", 32)
	blockID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, finality, created_at, updated_at
		) VALUES (?, ?, 42, ?, ?, now(), 'canonical', 'finalized', now(), now())`,
		blockID, f.blockchainID, blockHash, "0x"+strings.Repeat("5c", 32))

	// Read the effective policy: a trigger refuses a requirement that differs from the version it names.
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
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, confirmation_mode,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 42, ?, 'confirmed', true, ?, ?::numeric, ?,
			?, ?, 'count', ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, f.blockchainID, txHash, blockID, blockHash,
		f.signer.Address(), feeDisplay, strconv.FormatInt(feeSun, 10), policyID,
		version, required, required)

	eventID := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision,
			event_time, created_at, updated_at
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'tron_transaction_fee', 'node', 'canonical',
			'finalized', 1, now(), now(), now())`,
		eventID, f.blockchainID, blockID, blockHash, txID,
		"tron:"+txHash+":fee", txHash)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, (-?::numeric), ?, 'fee')`,
		uuid.New(), f.blockchainID, eventID, "payer:"+f.signer.Address(),
		f.assetID, f.signer.Address(), feeDisplay,
		"-"+strconv.FormatInt(feeSun, 10))
	testutil.RecordPayoutTransfer(t, f.db, txID)
	return txID
}

func TestTronWithdrawalSettles(t *testing.T) {
	t.Parallel()
	fixture := seedTronOutboundFixture(t)
	execution := fixture.claim(t)
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, fixture.signingRequest())
	if err != nil {
		t.Fatalf("sign: %v", err)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return tronoutbound.SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast: %v", err)
	}

	// Must differ from MaximumFeeSun (1_100_000), or posting the ceiling would pass as posting the fee.
	const actualFeeSun = int64(420_000)
	fixture.observeTronInclusion(t, prepared.TxHash, actualFeeSun)

	if err := fixture.store.SettleNext(context.Background(), "settler-1"); err != nil {
		t.Fatalf("settle: %v", err)
	}

	var status string
	if err := fixture.db.Raw(`SELECT status FROM withdrawals WHERE id = ?`,
		fixture.withdrawalID).Row().Scan(&status); err != nil {
		t.Fatalf("read the withdrawal: %v", err)
	}
	if status != "confirmed" {
		t.Fatalf("withdrawal is %s, want confirmed", status)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM withdrawal_reservations
		 WHERE withdrawal_id = ? AND status = 'active'
	`, fixture.withdrawalID); got != 0 {
		t.Fatalf("active holds = %d after settlement, want none", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM project_asset_postings
		 WHERE withdrawal_id = ? AND source_type = 'withdrawal_settlement'
	`, fixture.withdrawalID); got != 2 {
		t.Fatalf("settlement postings = %d, want principal and network fee", got)
	}
	var postedFee decimal.Decimal
	if err := fixture.db.Raw(`
		SELECT amount FROM project_asset_postings
		 WHERE withdrawal_id = ? AND role = 'network_fee'
	`, fixture.withdrawalID).Row().Scan(&postedFee); err != nil {
		t.Fatalf("read the fee posting: %v", err)
	}
	want := decimal.NewFromInt(actualFeeSun).Shift(-6)
	if !postedFee.Equal(want) {
		t.Fatalf("posted fee %s, want the fee actually charged %s", postedFee, want)
	}
}

// Tronscan agreeing with the node: these tests prove the node-side absence proof.
type agreeingTronscan struct{}

func (agreeingTronscan) ConfirmAbsent(context.Context, int64, []string) error { return nil }
