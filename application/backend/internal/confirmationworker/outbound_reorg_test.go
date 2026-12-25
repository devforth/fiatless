package confirmationworker

import (
	"context"
	"crypto/ecdsa"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

type tronReorgFixture struct {
	db            *gorm.DB
	store         *tronoutbound.Store
	signer        *tronReorgSigner
	blockchainID  uuid.UUID
	assetID       uuid.UUID
	withdrawalID  uuid.UUID
	accountID     uuid.UUID
	transactionID uuid.UUID
	txHash        string
}

// A real key: the Tron builder checks the signature recovers to the sender.
type tronReorgSigner struct {
	key     *ecdsa.PrivateKey
	address string
}

func (s *tronReorgSigner) Address() string { return s.address }

func (s *tronReorgSigner) Sign(digest []byte) ([]byte, error) {
	return crypto.Sign(digest, s.key)
}

// Every generic lane: a reorg of a settled payout's block changes none of its books, freezes nothing and tells its
// merchant nothing, once and again, and the payout is off chain until its transaction lands.
func TestAReorgLeavesASettledPayoutsBooks(t *testing.T) {
	t.Parallel()
	for _, lane := range []struct {
		name    string
		settle  func(t *testing.T) laneOrphan
		settled string
	}{
		{"tron", func(t *testing.T) laneOrphan { return seedSettledTronLane(t, false) }, "network_fee=0.42 principal=2.5"},
		{"solana spl with account rent",
			func(t *testing.T) laneOrphan { return settleSolanaLane(t, true, true, destinationRentLamports) },
			"network_fee=0.000005 principal=2.5 rent=0.00203928"},
		{"xrpl", func(t *testing.T) laneOrphan { return settleXRPLLane(t, false, true) },
			"network_fee=0.000012 principal=12.5"},
	} {
		t.Run(lane.name, func(t *testing.T) {
			orphan := lane.settle(t)
			for range 2 {
				projectCanonicalOrphan(t, orphan.db, orphan.transactionID, "reorg-projector")
				assertPayoutStands(t, orphan.db, orphan.withdrawalID, true)
				reinclude(t, orphan, false)
				assertPayoutStands(t, orphan.db, orphan.withdrawalID, false)
			}
			if got := settledByRole(t, orphan.db, orphan.withdrawalID); got != lane.settled {
				t.Fatalf("the settlement charges %q, want %q", got, lane.settled)
			}
		})
	}
}

func seedSettledTronWithdrawal(t *testing.T) tronReorgFixture {
	t.Helper()
	fixture := seedTronNetwork(t)

	execution, err := fixture.store.Claim(context.Background(), "tron-worker",
		[]uuid.UUID{fixture.blockchainID}, time.Minute)
	if err != nil || execution == nil {
		t.Fatalf("claim the Tron withdrawal: %v", err)
	}
	prepared, err := fixture.store.PrepareSignedTransaction(
		context.Background(), execution.Lease, fixture.signer, tronSigningRequest(time.Minute))
	if err != nil {
		t.Fatalf("sign the Tron withdrawal: %v", err)
	}
	if _, err := fixture.store.Broadcast(context.Background(), prepared,
		func(context.Context, []byte) (tronoutbound.SendOutcome, string, error) {
			return tronoutbound.SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("broadcast the Tron withdrawal: %v", err)
	}

	fixture.txHash = prepared.TxHash
	fixture.transactionID = observeTronInclusion(t, fixture, prepared.TxHash, 420_000)

	if err := fixture.store.SettleNext(context.Background(), "tron-settler"); err != nil {
		t.Fatalf("settle the Tron withdrawal: %v", err)
	}
	assertWithdrawalConfirmed(t, fixture.db, fixture.withdrawalID)
	return fixture
}

func observeTronInclusion(
	t *testing.T, fixture tronReorgFixture, txHash string, feeSun int64,
) uuid.UUID {
	t.Helper()
	// Bare lowercase hex: Tron's own spelling, as the decoder writes it.
	blockHash := strings.Repeat("5b", 32)
	blockID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_blocks (
			id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at
		) VALUES (?, ?, 42, ?, ?, now(), 'canonical', now(), now())`,
		blockID, fixture.blockchainID, blockHash, strings.Repeat("5c", 32))

	var policyID uuid.UUID
	var required, version int
	if err := fixture.db.Raw(`
		SELECT head.policy_id, policy.required_confirmation_count, policy.version
		  FROM confirmation_policy_heads AS head
		  JOIN confirmation_policies AS policy ON policy.id = head.policy_id
		 WHERE head.blockchain_id = ?
	`, fixture.blockchainID).Row().Scan(&policyID, &required, &version); err != nil {
		t.Fatalf("load the confirmation policy head: %v", err)
	}

	txID := uuid.New()
	feeDisplay := decimal.NewFromInt(feeSun).Shift(-6).String()
	mustExec(t, fixture.db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, succeeded, sender_address, recipient_address, fee, raw_fee,
			effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count,
			remaining_confirmation_count, progress_percent, confirmed_at,
			confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 42, ?, 'confirmed', true, ?,
			(SELECT withdrawal.destination_address FROM signed_transaction_intents AS intent
			   JOIN withdrawals AS withdrawal ON withdrawal.id = intent.withdrawal_id
			  WHERE intent.tx_hash = ?), ?::numeric, ?,
			?, ?, ?, ?, 0, 100, now(), now(), false, now(), now())`,
		txID, fixture.blockchainID, txHash, blockID, blockHash,
		fixture.signer.Address(), txHash, feeDisplay, strconv.FormatInt(feeSun, 10),
		policyID, version, required, required)

	eventID := uuid.New()
	mustExec(t, fixture.db, `
		INSERT INTO chain_events (
			id, blockchain_id, block_id, block_position, block_hash,
			chain_transaction_id, event_key, tx_id, event_kind, source, status,
			finality, allowlist_revision, event_time, created_at, updated_at
		) VALUES (?, ?, ?, 42, ?, ?, ?, ?, 'tron_transaction_fee', 'node',
			'canonical', 'finalized', 1, now(), now(), now())`,
		eventID, fixture.blockchainID, blockID, blockHash, txID,
		"tron:"+txHash+":fee", txHash)
	mustExec(t, fixture.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id,
			address, amount, raw_amount, kind
		) VALUES (?, ?, ?, ?, 0, ?, ?, (-?::numeric), ?, 'fee')`,
		uuid.New(), fixture.blockchainID, eventID,
		"payer:"+fixture.signer.Address(), fixture.assetID,
		fixture.signer.Address(), feeDisplay,
		"-"+strconv.FormatInt(feeSun, 10))
	testutil.RecordPayoutTransfer(t, fixture.db, txID)
	return txID
}

func mustExec(t *testing.T, db *gorm.DB, query string, args ...any) {
	t.Helper()
	if err := db.Exec(query, args...).Error; err != nil {
		t.Fatalf("exec %.60q: %v", query, err)
	}
}
