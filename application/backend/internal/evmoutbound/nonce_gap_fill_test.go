package evmoutbound

import (
	"database/sql"
	"errors"
	"math/big"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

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

// What the payout's page reads (admin-app src/api/withdrawals.ts NONCE_GAP_SQL): whose nonce holds it, the empty one just
// below, and what the newest fill did; nothing once nothing waits. A queued payout is read with its network.
func requireWaitingNonce(t *testing.T, db *gorm.DB, payout uuid.UUID, network *uuid.UUID, want string) {
	t.Helper()
	source, err := os.ReadFile(filepath.Join("..", "..", "..", "frontend", "admin-app", "src", "api", "withdrawals.ts"))
	if err != nil {
		t.Fatal(err)
	}
	statement := regexp.MustCompile("(?s)\nexport const NONCE_GAP_SQL = `([^`]*)`;").FindSubmatch(source)
	if statement == nil {
		t.Fatal("withdrawals.ts no longer holds NONCE_GAP_SQL as a literal")
	}
	named := strings.NewReplacer("$1::uuid", "CAST(@payout AS uuid)", "$2::uuid", "CAST(@network AS uuid)").
		Replace(string(statement[1]))
	var got []string
	testutil.WithPostgresRole(t, db, testutil.PostgresAdminRole, func(console *gorm.DB) {
		if err := console.Raw(`
			SELECT concat_ws(' ', CASE WHEN read.withdrawal_id <> CAST(@payout AS uuid) THEN read.kind || ' ahead:' END,
			       read.nonce, 'above', COALESCE(read.empty_nonce, 'none'), read.fill_nonce, read.fill_status,
			       read.fill_refusal_code)
			  FROM (`+named+`) AS read`, sql.Named("payout", payout), sql.Named("network", network)).
			Scan(&got).Error; err != nil {
			t.Fatal(err)
		}
	})
	if strings.Join(got, "; ") != want {
		t.Fatalf("the payout's page reads %q, want %q", got, want)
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
	requireWaitingNonce(t, fixture.db, prepared.WithdrawalID, nil, "7 above 6")
	// A queued payout waits behind the treasury's sent transaction, and its page offers that one's fill.
	queued := queuedMove(t, fixture.db, fixture.nativeAssetID, "payout", "1")
	requireWaitingNonce(t, fixture.db, queued, nil, "")
	requireWaitingNonce(t, fixture.db, queued, &fixture.blockchainID, "payout ahead: 7 above 6")
	requested, err := opstest.FillNonceGap(t, fixture.db, prepared.WithdrawalID, 6)
	if err != nil || requested.Nonce != "6" {
		t.Fatalf("the door answered %+v, %v; want the fill of nonce 6 below the payout's 7", requested, err)
	}
	requireWaitingNonce(t, fixture.db, prepared.WithdrawalID, nil, "7 above none 6 requested")
	var recorded string
	if err := fixture.db.Raw(`
		SELECT concat_ws(' ', fill.requested_by, audit.actor_id, audit.after_state ->> 'nonce', audit.metadata ->> 'payout_nonce',
		       audit.metadata ->> 'treasury' = fill.address, audit.metadata ->> 'reason' = fill.reason)
		  FROM evm_nonce_gap_fills AS fill JOIN audit_events AS audit ON audit.id = fill.audit_event_id
		 WHERE fill.id = ? AND audit.id = ? AND fill.address = ?`, requested.ID, requested.AuditEventID,
		fixture.signerAddress).Row().Scan(&recorded); err != nil || recorded != "owner@example.test owner@example.test 6 7 t t" {
		t.Fatalf("the fill records %q (%v), want the person, the nonces, the treasury and the reason", recorded, err)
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
			requested, err := opstest.FillNonceGap(t, fixture.db, prepared.WithdrawalID, 6)
			if err != nil {
				t.Fatal(err)
			}
			reconcilePayouts(t, fixture, node, 1)
			fill := loadGapFill(t, fixture.db, requested.ID)
			if fill.Status != "refused" || fill.Refusal == nil || *fill.Refusal != tc.code || fill.TxHash != nil {
				t.Fatalf("the fill is %+v, want refused as %s and never signed", fill, tc.code)
			}
			requireWaitingNonce(t, fixture.db, prepared.WithdrawalID, nil, "7 above 6 6 refused "+tc.code)
			for _, nonce := range sentNonces(t, node) {
				if nonce == 6 {
					t.Fatalf("a fill went out at nonce 6 over a chain at %d", tc.chainNonce)
				}
			}
			// A refused fill holds nothing: the same nonce is asked for again.
			if _, err := opstest.FillNonceGap(t, fixture.db, prepared.WithdrawalID, 6); err != nil {
				t.Fatalf("ask again after the refusal: %v", err)
			}
			requireWaitingNonce(t, fixture.db, prepared.WithdrawalID, nil, "7 above none 6 requested")
		})
	}
}

// The door refuses a nonce the gateway ever signed (its bytes may still land), and anything not below a waiting payout.
func TestTheGapFillDoorRefusesWhatItMustNotTake(t *testing.T) {
	t.Parallel()
	// Payout A at 7 failed on a proven consumed nonce; payout B then went out at 8.
	stuck := stuckPayouts()["in reconciliation"](t)
	fixture := stuck.fixture
	requireWaitingNonce(t, fixture.db, stuck.prepared.WithdrawalID, nil, "7 above 6")
	confirmPayoutChain(t, fixture.db, fixture.blockchainID, 1, testReorgDepth)
	signedA := reconciliationTestTransaction(t, stuck.prepared.SignedTransactionBytes())
	reconcilePayouts(t, fixture, consumedNonceNode(signedA), stuck.ticks)
	sinkProofs(t, fixture.db, fixture.blockchainID)
	if _, err := opstest.Fail(t, fixture.db, stuck.prepared.WithdrawalID); err != nil {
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

	requireWaitingNonce(t, fixture.db, withdrawalB, nil, "8 above none")
	requireWaitingNonce(t, fixture.db, stuck.prepared.WithdrawalID, nil, "")
	_, err = opstest.FillNonceGap(t, fixture.db, withdrawalB, 7)
	opstest.RequireRefusal(t, err, ops.GapFillNonceSignedByUs, "the fill")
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
	_, err = opstest.FillNonceGap(t, fixture.db, withdrawalB, 8)
	opstest.RequireRefusal(t, err, ops.GapFillNonceNotBelow, "the fill")
	_, err = opstest.FillNonceGap(t, fixture.db, stuck.prepared.WithdrawalID, 6)
	opstest.RequireRefusal(t, err, ops.GapFillPayoutNotWaiting, "the fill")
	if _, err := opstest.FillNonceGap(t, fixture.db, withdrawalB, 6); err != nil {
		t.Fatalf("control: the empty nonce 6 below B: %v", err)
	}
	_, err = opstest.FillNonceGap(t, fixture.db, withdrawalB, 6)
	opstest.RequireRefusal(t, err, ops.GapFillAlreadyRequested, "the fill")
	var fills int64
	if err := fixture.db.Raw(`SELECT count(*) FROM evm_nonce_gap_fills WHERE blockchain_id = ?`,
		fixture.blockchainID).Scan(&fills).Error; err != nil || fills != 1 {
		t.Fatalf("%d fills recorded (%v), want only the control's", fills, err)
	}
}

// The console's row must record this very fill, and one row asks for one fill (ops.TestEachDoorTakesItsOwnConsoleRowOnce
// holds the other doors; this one needs a sent EVM payout).
func TestTheGapFillDoorTakesItsOwnConsoleRowOnce(t *testing.T) {
	t.Parallel()
	fixture, prepared, _ := evictedPayoutFixture(t)
	const action, why = "admin_console.withdrawals.fill_nonce_gap", "the nonce is empty on the explorer"
	decision := map[string]any{"nonce": "6", "reason": why}
	press := func(nonce string, event uuid.UUID) (requested ops.RequestedNonceFill, err error) {
		testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			requested, err = ops.FillNonceGap(t.Context(), runtime, ops.FillNonceGapRequest{
				WithdrawalID: prepared.WithdrawalID, Nonce: nonce,
				Operator: "operator:console", Reason: why, ConsoleAuditEventID: event})
		})
		return requested, err
	}
	row := func(action, target string, decision map[string]any) uuid.UUID {
		return testutil.ConsoleAuditEvent(t, fixture.db, action, "withdrawal", target, decision)
	}
	payout := prepared.WithdrawalID.String()
	own := row(action, payout, decision)
	for name, tc := range map[string]struct {
		nonce string
		event uuid.UUID
	}{
		"no row":                {"6", uuid.New()},
		"a row of another door": {"6", row("admin_console.withdrawals.fail", payout, decision)},
		"another payout's row":  {"6", row(action, uuid.NewString(), decision)},
		"another nonce":         {"5", own},
		"another reason":        {"6", row(action, payout, map[string]any{"nonce": "6", "reason": "another"})},
		"no nonce":              {"", own},
		"a nonce below zero":    {"-1", own},
	} {
		if _, err := press(tc.nonce, tc.event); !errors.Is(err, ops.ErrInvalidConsoleDoor) {
			t.Fatalf("%s: the door answered %v, want an invalid request", name, err)
		}
	}
	requested, err := press("6", own)
	if err != nil || requested.By != "owner@example.test" || requested.ConsoleAuditEventID != own {
		t.Fatalf("the door on its own row = %+v, %v; want the person the row names", requested, err)
	}
	if _, err := press("6", own); err == nil || !strings.Contains(err.Error(), "was already used") {
		t.Fatalf("the same row again = %v, want it spent", err)
	}
}

// The page names the lowest nonce of the gap, as the lane fills no other; below the first nonce there is none.
func TestTheLowestEmptyNonceIsNamed(t *testing.T) {
	t.Parallel()
	fixture, prepared, _ := evictedPayoutFixture(t)
	if _, err := opstest.FillNonceGap(t, fixture.db, prepared.WithdrawalID, 4); err != nil {
		t.Fatal(err)
	}
	requireWaitingNonce(t, fixture.db, prepared.WithdrawalID, nil, "7 above 5 4 requested")

	first := seedPreparationFixture(t)
	fundPreparationAccount(t, first, first.nativeAssetID, "1")
	payout := createPreparationWithdrawal(t, first, first.nativeAssetID, "0.1")
	sent, err := first.store.PrepareSignedAttempt(t.Context(), claimPreparationWithdrawal(t, first, payout, time.Minute).Lease,
		testWallet(t, strings.Repeat("1", 64)), SignedAttemptEstimate{
			GasLimit: 21_000, LegacyGasPrice: big.NewInt(1_000_000_000), ProviderID: preparationProviderID,
		})
	if err != nil || sent.Nonce != 0 {
		t.Fatalf("prepare the first payout: %+v, %v", sent, err)
	}
	if err := first.store.AcceptBroadcast(t.Context(), sent, sent.TxHash); err != nil {
		t.Fatal(err)
	}
	requireWaitingNonce(t, first.db, payout, nil, "0 above none")
}

// The door waits for whoever changes the payout, so it judges the payout as that change leaves it.
func TestTheGapFillDoorWaitsForThePayoutsOwnChange(t *testing.T) {
	t.Parallel()
	fixture, prepared, _ := evictedPayoutFixture(t)
	settlement := fixture.db.Begin()
	defer settlement.Rollback()
	testutil.MustExec(t, settlement, `SELECT 1 FROM withdrawals WHERE id = ? FOR NO KEY UPDATE`, prepared.WithdrawalID)
	const why = "the nonce is empty on the explorer"
	request := ops.FillNonceGapRequest{WithdrawalID: prepared.WithdrawalID, Nonce: "6",
		Operator: "operator:console", Reason: why, ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, fixture.db,
			"admin_console.withdrawals.fill_nonce_gap", "withdrawal", prepared.WithdrawalID.String(),
			map[string]any{"nonce": "6", "reason": why})}
	answered := make(chan error, 1)
	go func() {
		_, err := ops.FillNonceGap(t.Context(), fixture.db, request)
		answered <- err
	}()
	testutil.WaitForLockWait(t, fixture.db, "evm_waiting_nonces")
	if err := settlement.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-answered; err != nil {
		t.Fatalf("the door after the payout's change: %v", err)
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
	testutil.MustExec(t, fixture.db, `UPDATE outbox_events SET payload = payload || '{"fixture": true}'
		WHERE aggregate_type = 'withdrawal' AND aggregate_id = ?`, prepared.WithdrawalID.String())
	requireWaitingNonce(t, fixture.db, queuedMove(t, fixture.db, fixture.nativeAssetID, "payout", "1"), &fixture.blockchainID, "")
	_, err := opstest.FillNonceGap(t, fixture.db, prepared.WithdrawalID, 6)
	opstest.RequireRefusal(t, err, ops.GapFillNotTheTreasury, "the fill")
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

// A failed payout's bytes land again before the scanner's newest block shows their nonce taken, so the schema refuses the
// fill at it: another network's fill goes out in the same tick, the refusal is reported every tick, and the fill ends as
// refused once that block shows the nonce taken.
func TestAFillTheSchemaRefusesStopsNoOtherNetwork(t *testing.T) {
	t.Parallel()
	r := evictedProof(t)
	r.prove(t, 2)
	r.fail(t)
	r.sendNext(t)
	rollBackAbove(t, r.fixture, 0, 9)
	refused, err := opstest.FillNonceGap(t, r.fixture.db, r.next, 7)
	if err != nil {
		t.Fatalf("ask for the fill of the emptied nonce 7: %v", err)
	}
	landWithdrawalTransaction(t, r.fixture.db, r.fixture.blockchainID, r.first.TxHash, "detected")

	other := seedPreparationNetwork(t, r.fixture.db, "8454")
	waiting := prepareReconciliationPayout(t, other)
	if err := other.store.AcceptBroadcast(t.Context(), waiting, waiting.TxHash); err != nil {
		t.Fatal(err)
	}
	honest, err := opstest.FillNonceGap(t, r.fixture.db, waiting.WithdrawalID, 6)
	if err != nil {
		t.Fatalf("ask for the other network's fill: %v", err)
	}
	node, otherNode := treasuryNonceNode(r.signed, 7), treasuryNonceNode(r.signed, 6)
	nodes := map[uuid.UUID]NodeRPC{r.fixture.blockchainID: node, other.blockchainID: otherNode}
	asRuntime(t, r.fixture, nodes, func(worker *Worker) {
		for tick := range 3 {
			testutil.RequireRefusal(t, worker.ReconcileNext(t.Context()), "23514",
				"a nonce gap fill takes only a nonce never signed by the gateway, below a waiting payout", "the tick")
			if fill := loadGapFill(t, r.fixture.db, honest.ID); fill.Status != "signed" ||
				!slices.Contains(sentNonces(t, otherNode), 6) {
				t.Fatalf("tick %d: the other network's fill is %+v, its node got %v; want it signed and sent", tick, fill,
					sentNonces(t, otherNode))
			}
			if fill := loadGapFill(t, r.fixture.db, refused.ID); fill.Status != "requested" || fill.TxHash != nil {
				t.Fatalf("tick %d: the refused fill is %+v, want requested and unsigned", tick, fill)
			}
		}
		node.nonce, node.canonicalNonce = 8, 8
		if err := worker.ReconcileNext(t.Context()); err != nil {
			t.Fatalf("the tick after the newest block shows nonce 7 taken: %v", err)
		}
	})
	if fill := loadGapFill(t, r.fixture.db, refused.ID); fill.Status != "refused" || fill.Refusal == nil ||
		*fill.Refusal != gapNonceTakenCode || slices.Contains(sentNonces(t, node), 7) {
		t.Fatalf("the fill is %+v and the node got %v, want refused as taken and never sent", fill, sentNonces(t, node))
	}
}
