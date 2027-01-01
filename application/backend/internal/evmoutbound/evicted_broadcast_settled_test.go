package evmoutbound

import (
	"bytes"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Lands the evicted fixture's payout, confirmed as the scanner writes it with succeeded's outcome, and settles it.
func settleLandedPayout(
	t *testing.T, fixture preparationFixture, prepared PreparedSignedAttempt, succeeded bool,
) models.ChainTransaction {
	t.Helper()
	db := fixture.db
	now := databaseTime(t, db)
	policyID := uuid.New()
	testutil.MustExec(t, db, `
		INSERT INTO confirmation_policies (
			id, blockchain_id, version, required_confirmation_count,
			created_by, change_reason, activated_at, created_at
		) VALUES (?, ?, 1, 1, 'settled-eviction-test', 'fixture', ?, ?)`,
		policyID, fixture.blockchainID, now.Add(-time.Minute), now.Add(-2*time.Minute))
	blockID, blockHash := uuid.New(), "0x"+strings.Repeat("c", 64)
	testutil.MustExec(t, db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, 1, ?, ?, now(), 'canonical')`,
		blockID, fixture.blockchainID, blockHash, checkpointBlock)
	required := int64(1)
	transaction := models.ChainTransaction{ID: uuid.New(), BlockchainID: fixture.blockchainID, TxHash: prepared.TxHash,
		RequiredConfirmationCount: &required}
	testutil.MustExec(t, db, `
		INSERT INTO chain_transactions (
			id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position, inclusion_block_hash,
			state, succeeded, sender_address, metadata, recipient_address, fee, raw_fee,
			effective_policy_id, effective_policy_version, required_confirmation_count,
			current_confirmation_count, remaining_confirmation_count, progress_percent, required_position,
			processed_position, confirmed_at, confirmation_calculated_at, scanner_stale, created_at, updated_at
		) VALUES (?, ?, ?, ?, 1, ?, 'confirmed', ?, ?, jsonb_build_object('nonce', ?::numeric), ?, 0.000021, '21000000000000', ?, 1, 1,
			1, 0, 100, 1, 1, now(), now(), false, now(), now())`,
		transaction.ID, fixture.blockchainID, prepared.TxHash, blockID, blockHash, succeeded,
		fixture.signerAddress, prepared.Nonce, strings.ToLower(storeDestination), policyID)
	event := func(kind, key string) uuid.UUID {
		id := uuid.New()
		testutil.MustExec(t, db, `
			INSERT INTO chain_events (
				id, blockchain_id, block_id, block_position, block_hash, chain_transaction_id, event_key, tx_id,
				event_kind, source, status, finality, allowlist_revision, event_time, created_at, updated_at
			) VALUES (?, ?, ?, 1, ?, ?, ?, ?, ?, 'node', 'canonical', 'confirmed', 1, now(), now(), now())`,
			id, fixture.blockchainID, blockID, blockHash, transaction.ID, "evm:"+prepared.TxHash+":"+key,
			prepared.TxHash, kind)
		return id
	}
	effect := func(eventID, assetID uuid.UUID, key, address, amount, raw, kind string, index int) {
		testutil.MustExec(t, db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, ?)`,
			uuid.New(), fixture.blockchainID, eventID, key, index, assetID, address, amount, raw, kind)
	}
	if succeeded {
		transfer := event("evm_erc20_transfer", "transfer")
		effect(transfer, fixture.tokenAssetID, "from:"+fixture.signerAddress, fixture.signerAddress,
			"-1.25", "-1250000", "balance_delta", 0)
		effect(transfer, fixture.tokenAssetID, "to:"+strings.ToLower(storeDestination),
			strings.ToLower(storeDestination), "1.25", "1250000", "balance_delta", 1)
	}
	effect(event("evm_transaction_fee", "fee"), fixture.nativeAssetID, "payer:"+fixture.signerAddress,
		fixture.signerAddress, "-0.000021", "-21000000000000", "fee", 0)

	want := models.WithdrawalStatusConfirmed
	if !succeeded {
		want = models.WithdrawalStatusFailed
	}
	if result, err := fixture.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "settlement"); err != nil ||
		!result.Settled || result.Status != want {
		t.Fatalf("settle the landed payout: %+v %v; want it %s", result, err, want)
	}
	return transaction
}

// A reorg takes a settled payout's block and the node loses the bytes. A payout that paid is sent again, the same bytes
// at the same nonce, while that nonce is free at the scanner's block; one the chain failed was reported failed and
// never is. Neither is flagged, and nothing of either moves.
func TestAReorgedOutSettledPayoutIsSentAgainByteForByte(t *testing.T) {
	t.Parallel()
	for _, succeeded := range []bool{true, false} {
		for _, node := range []string{"nonce free", "nonce taken", "fee cap under the base fee"} {
			t.Run(fmt.Sprintf("succeeded=%t/%s", succeeded, node), func(t *testing.T) {
				t.Parallel()
				fixture, prepared, signed, _ := settledPayoutReorgedOut(t, succeeded)
				want := loadReorgedPayout(t, fixture.db, prepared.WithdrawalID)
				if want.Allocation != "confirmed" || want.Nonces != 1 || !strings.HasSuffix(want.Books, "off_chain=true") {
					t.Fatalf("premise: the reorged settled payout is %+v, want it off chain", want)
				}

				rpc := evictionNode(signed)
				rpc.header = underCap(signed)
				wantSent := 0
				switch node {
				case "nonce taken":
					rpc.canonicalNonce = signed.Nonce() + 1
				case "fee cap under the base fee":
					rpc.header.BaseFee = new(big.Int).Add(signed.GasFeeCap(), big.NewInt(1))
				case "nonce free":
					if succeeded {
						wantSent = 1
					}
				}
				reconcilePayouts(t, fixture, rpc, 1)
				if len(rpc.sent) != wantSent {
					t.Fatalf("sent %d times, want %d", len(rpc.sent), wantSent)
				}
				for _, wire := range rpc.sent {
					if !bytes.Equal(wire, prepared.SignedTransactionBytes()) {
						t.Fatal("the resend was not the persisted bytes")
					}
				}
				if got := loadReorgedPayout(t, fixture.db, prepared.WithdrawalID); got != want {
					t.Fatalf("the resend moved the payout: %+v, was %+v", got, want)
				}
				if flags := loadPayoutFlags(t, fixture.db, prepared.WithdrawalID); len(flags) != 0 {
					t.Fatalf("a settled payout was flagged: %+v", flags)
				}
			})
		}
	}
}

// The pass over the payouts a reorg took starts from the reverted transactions. On statistics from before the settled
// payouts, or on none, it started from those payouts and read the network's transactions for each: past every deadline.
func TestTheReorgedPayoutReadsLeaveTheSettledPayoutsAlone(t *testing.T) {
	t.Parallel()
	const settled = 3000
	fixture, prepared, _ := evictedPayoutFixture(t)
	landing := canonicalSettlementFixture{
		broadcast:   broadcastFixture{db: fixture.db, store: fixture.store, prepared: prepared},
		transaction: settleLandedPayout(t, fixture, prepared, true),
	}
	testutil.MustExec(t, fixture.db, `ANALYZE`)
	testutil.SettledCopies(t, fixture.db, prepared.WithdrawalID, settled)
	reverseCanonicalOutbound(t, landing, "reorg")
	tables := []string{"withdrawals", "signed_transaction_intents", "evm_nonce_allocations", "chain_transactions"}
	networks := []uuid.UUID{fixture.blockchainID}
	for _, statistics := range []string{"from before the payouts", "none"} {
		if statistics == "none" {
			testutil.MustExec(t, fixture.db, clearStatistics)
		}
		if err := fixture.db.Transaction(func(tx *gorm.DB) error {
			testutil.MustExec(t, tx, `SET LOCAL statement_timeout = '20s'`)
			store, err := NewStore(tx)
			if err != nil {
				return err
			}
			before := testutil.RowsRead(t, tx, tables...)
			resent, err := store.broadcastPayoutsNotLanded(t.Context(), networks, 0)
			if err != nil {
				return err
			}
			if _, err := store.consumedPayoutCandidates(t.Context(), networks, 1); err != nil {
				return err
			}
			read := testutil.RowsRead(t, tx, tables...) - before
			t.Logf("statistics %s: both reads took %d rows", statistics, read)
			if len(resent) != 1 || resent[0].WithdrawalID != prepared.WithdrawalID {
				t.Errorf("statistics %s: %d payouts to send again, want the one a reorg took", statistics, len(resent))
			}
			if read > 60 {
				t.Errorf("statistics %s: %d rows read for one payout beside %d settled", statistics, read, settled)
			}
			return nil
		}); err != nil {
			t.Fatalf("statistics %s: %v", statistics, err)
		}
	}
}
