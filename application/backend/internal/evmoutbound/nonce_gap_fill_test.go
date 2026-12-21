package evmoutbound

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

const gapFillReason = "the treasury's nonce 6 is empty at the latest block and the payout waits at 7"

// The CLI runs the door with the process's own credentials: the runtime role.
func requestGapFill(t *testing.T, db *gorm.DB, withdrawalID uuid.UUID, nonce uint64) (ops.RequestedNonceGapFill, error) {
	t.Helper()
	var (
		requested ops.RequestedNonceGapFill
		err       error
	)
	testutil.WithPostgresRole(t, db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		requested, err = ops.RequestNonceGapFill(t.Context(), runtime, ops.NonceGapFillRequest{
			WithdrawalID: withdrawalID, Nonce: nonce, Operator: "owner@example.test", Reason: gapFillReason,
		})
	})
	return requested, err
}

type gapFill struct {
	Status  string  `gorm:"column:status"`
	Refusal *string `gorm:"column:refusal_code"`
	TxHash  *string `gorm:"column:tx_hash"`
}

func loadGapFill(t *testing.T, db *gorm.DB, id uuid.UUID) gapFill {
	t.Helper()
	var fill gapFill
	if err := db.Raw(`SELECT status, refusal_code, tx_hash FROM evm_nonce_gap_fills WHERE id = ?`, id).
		Scan(&fill).Error; err != nil {
		t.Fatal(err)
	}
	return fill
}

func requireGapFillRefusal(t *testing.T, err error, code string) {
	t.Helper()
	var refusal *ops.NonceGapFillRefusal
	if !errors.As(err, &refusal) || refusal.Code != code {
		t.Fatalf("the gap fill door answered %v, want its %s refusal", err, code)
	}
}

// A payout signed above a nonce nothing fills gets the nonce filled by a zero-value transfer to the
// treasury that the lane signs through its own signer, recorded before it is sent, and ended once the nonce is taken
// below the followed reorg depth.
func TestAGapBelowAWaitingPayoutIsFilledThroughTheDoor(t *testing.T) {
	t.Parallel()
	fixture, prepared, signed := evictedPayoutFixture(t)
	// The chain's nonce is 6: nonce 6 is empty, below the payout's 7.
	node := evictionNode(signed)
	node.nonce, node.canonicalNonce = 6, 6
	requested, err := requestGapFill(t, fixture.db, prepared.WithdrawalID, 6)
	if err != nil || requested.Treasury != fixture.signerAddress || requested.PayoutNonce != "7" {
		t.Fatalf("the door answered %+v, %v; want the fill of nonce 6 below the payout's 7", requested, err)
	}
	reconcilePayouts(t, fixture, node, 1)

	fill := loadGapFill(t, fixture.db, requested.ID)
	if fill.Status != "signed" || fill.TxHash == nil {
		t.Fatalf("the fill is %+v, want signed and recorded", fill)
	}
	var sentFill *types.Transaction
	for _, wire := range node.sent {
		var transaction types.Transaction
		if err := transaction.UnmarshalBinary(wire); err != nil {
			t.Fatal(err)
		}
		if transaction.Nonce() == 6 {
			sentFill = &transaction
		}
	}
	if sentFill == nil || strings.ToLower(sentFill.Hash().Hex()) != *fill.TxHash {
		t.Fatalf("sent %v, want the recorded fill at nonce 6", sentNonces(t, node))
	}
	sender, err := types.Sender(types.LatestSignerForChainID(sentFill.ChainId()), sentFill)
	if err != nil || sentFill.To() == nil || *sentFill.To() != sender || sentFill.Value().Sign() != 0 ||
		strings.ToLower(sender.Hex()) != fixture.signerAddress || len(sentFill.Data()) != 0 {
		t.Fatalf("the fill goes from %s to %v with value %s, want a zero-value transfer from the treasury to itself",
			sender.Hex(), sentFill.To(), sentFill.Value())
	}

	// The node lost it: the same bytes go out again; nothing is signed twice.
	if again := fillSendsAfterTick(t, fixture, node, *fill.TxHash); again != 1 {
		t.Fatalf("the lost fill went out %d more times, want once", again)
	}

	// The newest block shows the fill and the payout taken, and the proof is read at the confirmed tip: a followed reorg
	// can still take that block and empty the nonce, so the fill neither ends nor goes out again.
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip)
	node.canonicalNonce = 8
	if again := fillSendsAfterTick(t, fixture, node, *fill.TxHash); again != 0 {
		t.Fatalf("the fill went out %d more times over a nonce the newest block shows taken", again)
	}
	if fill := loadGapFill(t, fixture.db, requested.ID); fill.Status != "signed" {
		t.Fatalf("the fill is %+v while a followed reorg can empty its nonce, want still signed", fill)
	}
	if proofs := loadAddressProofs(t, fixture, 6); strings.Join(proofs, ",") != "2/8/1" {
		t.Fatalf("proofs for the fill's nonce: %v, want one at the confirmed tip", proofs)
	}

	// One more block sinks the proof below the depth: the fill ends.
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, proofTip+1)
	reconcilePayouts(t, fixture, node, 1)
	if fill := loadGapFill(t, fixture.db, requested.ID); fill.Status != "filled" {
		t.Fatalf("the fill is %+v once its proof sank below the reorg depth, want filled", fill)
	}
}

// One reconciliation tick; the sends at the fill's nonce 6, every one the recorded bytes.
func fillSendsAfterTick(t *testing.T, fixture preparationFixture, node *fakeOutboundNode, hash string) int {
	t.Helper()
	sends := len(node.sent)
	reconcilePayouts(t, fixture, node, 1)
	again := 0
	for _, wire := range node.sent[sends:] {
		var transaction types.Transaction
		if err := transaction.UnmarshalBinary(wire); err == nil && transaction.Nonce() == 6 {
			if strings.ToLower(transaction.Hash().Hex()) != hash {
				t.Fatalf("a second fill was signed at nonce 6")
			}
			again++
		}
	}
	return again
}

// The lane signs nothing unless the nonce is the empty one at the scanner's newest block.
func TestTheLaneRefusesAGapFillForANonceThatIsNotTheEmptyOne(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		chainNonce uint64
		code       string
	}{
		"something took it":          {chainNonce: 7, code: gapNonceTakenCode},
		"a lower nonce is empty too": {chainNonce: 5, code: gapNonceLowerEmptyCode},
	} {
		t.Run(name, func(t *testing.T) {
			fixture, prepared, signed := evictedPayoutFixture(t)
			node := evictionNode(signed)
			node.nonce, node.canonicalNonce = tc.chainNonce, tc.chainNonce
			requested, err := requestGapFill(t, fixture.db, prepared.WithdrawalID, 6)
			if err != nil {
				t.Fatal(err)
			}
			reconcilePayouts(t, fixture, node, 1)
			fill := loadGapFill(t, fixture.db, requested.ID)
			if fill.Status != "refused" || fill.Refusal == nil || *fill.Refusal != tc.code || fill.TxHash != nil {
				t.Fatalf("the fill is %+v, want refused as %s and never signed", fill, tc.code)
			}
			for _, nonce := range sentNonces(t, node) {
				if nonce == 6 {
					t.Fatalf("a fill went out at nonce 6 over a chain at %d", tc.chainNonce)
				}
			}
		})
	}
}

// The door refuses a nonce the gateway ever signed (its bytes may still land), and anything not below a waiting payout.
func TestTheGapFillDoorRefusesWhatItMustNotTake(t *testing.T) {
	t.Parallel()
	// Payout A at 7 failed on a proven consumed nonce; payout B then went out at 8.
	stuck := stuckPayouts()["in reconciliation"](t)
	fixture := stuck.fixture
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
	signedA := reconciliationTestTransaction(t, stuck.prepared.SignedTransactionBytes())
	reconcilePayouts(t, fixture, consumedNonceNode(signedA), stuck.ticks)
	sinkProofs(t, fixture.db, fixture.blockchainID)
	if _, err := failConsumedPayoutAsRuntime(t, fixture.db, consumedPayoutRequest(t, fixture.db,
		stuck.prepared.WithdrawalID)); err != nil {
		t.Fatalf("fail payout A: %v", err)
	}
	withdrawalB := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "0.1")
	execution := claimPreparationWithdrawal(t, fixture, withdrawalB, 2*time.Minute)
	preparedB, err := fixture.store.PrepareSignedAttempt(t.Context(), execution.Lease,
		testWallet(t, strings.Repeat("1", 64)), SignedAttemptEstimate{
			ObservedPendingNonce: 8, GasLimit: 21_000, LegacyGasPrice: big.NewInt(1_000_000_000),
			ProviderID: preparationProviderID,
		})
	if err != nil || preparedB.Nonce != 8 {
		t.Fatalf("prepare payout B: %+v %v", preparedB, err)
	}
	if err := fixture.store.AcceptBroadcast(t.Context(), preparedB, preparedB.TxHash); err != nil {
		t.Fatal(err)
	}

	_, err = requestGapFill(t, fixture.db, withdrawalB, 7)
	requireGapFillRefusal(t, err, ops.GapFillNonceSignedByUs)
	// The schema holds the same line for a writer that skips the door.
	auditID := uuid.New()
	testutil.MustExec(t, fixture.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.test', 'withdrawal.nonce_gap_fill_requested', 'withdrawal', ?,
		        clock_timestamp())`, auditID, withdrawalB.String())
	testutil.RequireRefusal(t, fixture.db.Exec(`
		INSERT INTO evm_nonce_gap_fills (blockchain_id, address, nonce, withdrawal_id, requested_by, reason, audit_event_id)
		VALUES (?, ?, 7, ?, 'owner@example.test', 'probe', ?)`, fixture.blockchainID, fixture.signerAddress,
		withdrawalB, auditID).Error, "23514",
		"a nonce gap fill takes only a nonce never signed by the gateway, below a waiting payout",
		"a fill at a nonce payout A was signed at")
	_, err = requestGapFill(t, fixture.db, withdrawalB, 8)
	requireGapFillRefusal(t, err, ops.GapFillNonceNotBelow)
	_, err = requestGapFill(t, fixture.db, stuck.prepared.WithdrawalID, 6)
	requireGapFillRefusal(t, err, ops.GapFillPayoutNotWaiting)
	if _, err := requestGapFill(t, fixture.db, withdrawalB, 6); err != nil {
		t.Fatalf("control: the empty nonce 6 below B: %v", err)
	}
	_, err = requestGapFill(t, fixture.db, withdrawalB, 6)
	requireGapFillRefusal(t, err, ops.GapFillAlreadyRequested)
	var fills int64
	if err := fixture.db.Raw(`SELECT count(*) FROM evm_nonce_gap_fills WHERE blockchain_id = ?`,
		fixture.blockchainID).Scan(&fills).Error; err != nil || fills != 1 {
		t.Fatalf("%d fills recorded (%v), want only the control's", fills, err)
	}
}

// A sweep waits at its deposit address, and the lane signs fills with the treasury key alone: the door leaves that
// gap to an operator, by name.
func TestTheGapFillDoorLeavesADepositAddresssGapToAnOperator(t *testing.T) {
	t.Parallel()
	fixture, prepared, _ := evictedPayoutFixture(t)
	wallet := testutil.SeedDepositWallet(t, fixture.db, fixture.blockchainID, "gap-fill-deposit")
	// The fixture's payout, recast: the payout events it announced before are the fixture's, as no sweep announces any.
	testutil.WithTriggersDisabled(t, fixture.db, "withdrawals", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `
			UPDATE withdrawals SET kind = 'sweep', source_wallet_id = wallet.id, source_address = wallet.address,
			       max_fee_atomic = 21000, external_id = NULL, new_destination = NULL
			  FROM deposit_wallets AS wallet
			 WHERE wallet.id = ? AND withdrawals.id = ?`, wallet, prepared.WithdrawalID)
	})
	testutil.WithTriggersDisabled(t, fixture.db, "outbox_events", func(tx *gorm.DB) {
		testutil.MustExec(t, tx, `UPDATE outbox_events SET payload = payload || '{"fixture": true}'
			WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?`, prepared.WithdrawalID.String())
	})
	_, err := requestGapFill(t, fixture.db, prepared.WithdrawalID, 6)
	requireGapFillRefusal(t, err, ops.GapFillNotTheTreasury)
	var fills int64
	if err := fixture.db.Raw(`SELECT count(*) FROM evm_nonce_gap_fills WHERE withdrawal_id = ?`,
		prepared.WithdrawalID).Scan(&fills).Error; err != nil || fills != 0 {
		t.Fatalf("%d fills recorded (%v), want none", fills, err)
	}
}

// The schema holds the same line whoever writes: never a nonce the gateway signed, and signed bytes never change.
func TestTheSchemaKeepsAGapFillToAnEmptyNonce(t *testing.T) {
	t.Parallel()
	fixture, prepared, _ := evictedPayoutFixture(t)
	auditID := uuid.New()
	testutil.MustExec(t, fixture.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
		VALUES (?, 'admin_user', 'owner@example.test', 'withdrawal.nonce_gap_fill_requested', 'withdrawal', ?,
		        clock_timestamp())`, auditID, prepared.WithdrawalID.String())
	insert := `
		INSERT INTO evm_nonce_gap_fills (blockchain_id, address, nonce, withdrawal_id, requested_by, reason, audit_event_id)
		VALUES (?, ?, ?::numeric, ?, 'owner@example.test', 'probe', ?) RETURNING id`
	for nonce, refusal := range map[string]string{"7": "its own nonce", "8": "above it"} {
		testutil.RequireRefusal(t, fixture.db.Exec(insert, fixture.blockchainID, fixture.signerAddress, nonce,
			prepared.WithdrawalID, auditID).Error, "23514",
			"a nonce gap fill takes only a nonce never signed by the gateway, below a waiting payout",
			"a fill at the payout's "+refusal)
	}
	var row struct {
		ID uuid.UUID `gorm:"column:id"`
	}
	if err := fixture.db.Raw(insert, fixture.blockchainID, fixture.signerAddress, "6", prepared.WithdrawalID,
		auditID).Scan(&row).Error; err != nil {
		t.Fatalf("control: a fill of the empty nonce 6: %v", err)
	}
	id := row.ID
	sign := `UPDATE evm_nonce_gap_fills SET status = 'signed', tx_hash = ?, signed_transaction_bytes = ?
		WHERE id = ?`
	if err := fixture.db.Exec(sign, "0x"+strings.Repeat("ab", 32), []byte{1}, id).Error; err != nil {
		t.Fatalf("sign the fill: %v", err)
	}
	testutil.RequireRefusal(t, fixture.db.Exec(`UPDATE evm_nonce_gap_fills SET signed_transaction_bytes = ? WHERE id = ?`,
		[]byte{2}, id).Error, "55000", "a nonce gap fill changes only its status, once signed never its bytes",
		"re-sign a signed fill")
	testutil.RequireRefusal(t, fixture.db.Exec(`DELETE FROM evm_nonce_gap_fills WHERE id = ?`, id).Error, "55000",
		"a nonce gap fill is evidence and is never deleted", "delete a fill")
	testutil.RequireRefusal(t, fixture.db.Exec(`UPDATE evm_nonce_gap_fills SET status = 'refused',
		refusal_code = 'probe', tx_hash = NULL, signed_transaction_bytes = NULL WHERE id = ?`, id).Error,
		"55000", "a nonce gap fill changes only its status, once signed never its bytes", "refuse a signed fill")
}
