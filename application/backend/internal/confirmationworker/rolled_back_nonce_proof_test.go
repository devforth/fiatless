package confirmationworker_test

import (
	"math/big"
	"strings"
	"testing"

	evmruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtime"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/ops/opstest"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The api started again with this EVM_MAX_REORG_DEPTH.
func (lane *consumedNonceLane) followReorgs(t *testing.T, depth uint64) {
	t.Helper()
	config := evmLaneRuntimeConfig()
	config.MaxReorgDepth = depth
	bundle, err := evmruntime.NewBundle(t.Context(), lane.db, []evmruntime.Network{{
		BlockchainID: lane.blockchainID, ChainID: evmLaneChainID, NodeProvider: "evm-consumed-nonce", Node: lane.node,
		State: evmLaneState{},
	}}, config)
	if err != nil {
		t.Fatalf("compose the EVM runtime: %v", err)
	}
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the EVM runtime: %v", err)
	}
	lane.bundle = bundle
}

func (lane *consumedNonceLane) grow(t *testing.T, through uint64) {
	t.Helper()
	lane.node.forkFrom(lane.node.head+1, through)
}

func (lane *consumedNonceLane) signedBytes(t *testing.T, withdrawalID uuid.UUID) *types.Transaction {
	t.Helper()
	var wire []byte
	if err := lane.db.Raw(`SELECT signed_transaction_bytes FROM signed_transaction_intents WHERE withdrawal_id = ?`,
		withdrawalID).Row().Scan(&wire); err != nil {
		t.Fatal(err)
	}
	var signed types.Transaction
	if err := signed.UnmarshalBinary(wire); err != nil {
		t.Fatal(err)
	}
	return &signed
}

// The next payout claimed and sent, as the payouts' lane does.
func (lane *consumedNonceLane) sendPayout(t *testing.T, assetID uuid.UUID, depth uint64) uuid.UUID {
	t.Helper()
	payout := seedEVMWithdrawal(t, lane.db, lane.blockchainID, assetID)
	lane.sendQueued(t, depth)
	return payout
}

func (lane *consumedNonceLane) sendQueued(t *testing.T, depth uint64) {
	t.Helper()
	testutil.WithPostgresRole(t, lane.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		worker := payoutWorker(t, runtime, lane.blockchainID, lane.payoutNode, lane.signer, depth)
		for range 3 {
			if err := worker.ProcessNext(t.Context()); err != nil {
				t.Fatalf("send the next payout: %v", err)
			}
		}
	})
}

func (lane *consumedNonceLane) statusOf(t *testing.T, payout uuid.UUID) (status string) {
	t.Helper()
	if err := lane.db.Raw(`SELECT status FROM withdrawals WHERE id = ?`, payout).Row().Scan(&status); err != nil {
		t.Fatal(err)
	}
	return status
}

// The chain from block 18 becomes another one, without the outside transaction: deeper than the scanner follows, so it
// halts; the operator raises EVM_MAX_REORG_DEPTH and clears the halt, as operate/incidents/halted-scanner says.
func (lane *consumedNonceLane) reorgPastDepth(t *testing.T, raised uint64) {
	t.Helper()
	lane.node.forkFrom(18, 27)
	for range 3 {
		_ = runLiveTaskExpectingFailure(t, lane.bundle.Tasks(), "canonical-evm-live")
	}
	var halt string
	if err := lane.db.Raw(`SELECT COALESCE(halt_reason, 'none') FROM chain_sync_checkpoints WHERE blockchain_id = ?
		AND stream = 'live:evm:canonical:v1'`, lane.blockchainID).Row().Scan(&halt); err != nil ||
		!strings.Contains(halt, "reorg_depth_exceeded") {
		t.Fatalf("premise: the scanner's halt is %q (%v), want reorg_depth_exceeded", halt, err)
	}
	const why = "read on the explorer"
	event := testutil.ConsoleAuditEvent(t, lane.db, "admin_console.scanners.clear_halt", "blockchain",
		lane.blockchainID.String(), map[string]any{"reason": why})
	if _, err := ops.ClearHalt(t.Context(), lane.db, ops.ClearHaltRequest{NetworkID: lane.blockchainID,
		Operator: "operator:console", Reason: why, ConsoleAuditEventID: event}); err != nil {
		t.Fatalf("premise: clear the halt: %v", err)
	}
	lane.followReorgs(t, raised)
	drainTo(t, lane.db, lane.bundle, lane.blockchainID, 28)
	lane.runLanes(t, raised, 3)
}

// Mines the transactions one after the other, each confirmed before the next.
func (lane *consumedNonceLane) land(t *testing.T, depth uint64, transactions ...*types.Transaction) {
	t.Helper()
	for _, transaction := range transactions {
		lane.landAs(t, depth, transaction, types.ReceiptStatusSuccessful)
	}
}

func (lane *consumedNonceLane) landAs(t *testing.T, depth uint64, transaction *types.Transaction, status uint64) {
	t.Helper()
	at := lane.node.head + 1
	lane.grow(t, at+2)
	lane.node.mineTreasuryTransaction(at, transaction)
	lane.node.receipt.Status = status
	drainTo(t, lane.db, lane.bundle, lane.blockchainID, int64(at)+3) //nolint:gosec // G115: a test's height
	lane.runLanes(t, depth, 3)
}

// How many of these transactions stand confirmed and successful.
func (lane *consumedNonceLane) standing(t *testing.T, transactions ...*types.Transaction) (paid int) {
	t.Helper()
	for _, transaction := range transactions {
		if landed := landedTx(t, lane.db, lane.blockchainID, transaction.Hash().Hex()); landed.State == "confirmed" &&
			landed.Succeeded == "true" {
			paid++
		}
	}
	return paid
}

// A person failed a payout once an outside transaction held its nonce below every followed reorg, and the merchant paid
// it again. A deeper reorg halts the scanner; the operator raises EVM_MAX_REORG_DEPTH and clears the halt, as
// operate/incidents/halted-scanner says. The outside transaction is gone: the nonce is empty below the second payout.
func TestAPayoutFailedOnAProofADeepReorgTookIsPaidOnce(t *testing.T) {
	t.Parallel()
	lane := seedConsumedNonceLane(t)
	lane.nameTheTreasuryWallet(t)
	var assetID uuid.UUID
	if err := lane.db.Raw(`SELECT chain_asset_id FROM withdrawals WHERE id = ?`, lane.withdrawalID).Row().
		Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	const followed, raised = 2, 12
	lane.followReorgs(t, followed)
	lane.runLanes(t, followed, 2)
	lane.grow(t, 24)
	drainTo(t, lane.db, lane.bundle, lane.blockchainID, 25)
	lane.runLanes(t, followed, 2)
	if _, err := opstest.Fail(t, lane.db, lane.withdrawalID); err != nil {
		t.Fatalf("premise: fail the payout on its sunk proof: %v", err)
	}
	repeat := lane.sendPayout(t, assetID, followed)
	again := lane.signedBytes(t, repeat)
	if status := lane.statusOf(t, repeat); status != "broadcast" || again.Nonce() != 1 {
		t.Fatalf("premise: the merchant's second payout is %s at nonce %d, want sent at 1", status, again.Nonce())
	}

	lane.reorgPastDepth(t, raised)

	if status := lane.statusOf(t, repeat); status != "broadcast" {
		t.Fatalf("premise: the second payout is %s, want still waiting", status)
	}
	// Whoever is first at nonce 0: the fill, or the failed payout's public bytes, which anyone can send. The second
	// payout lands behind it.
	first := lane.payoutTx
	if requested, err := opstest.FillNonceGap(t, lane.db, repeat, 0); err != nil {
		t.Errorf("nonce 0 is empty and the second payout waits on it; Fill empty nonce answers %v", err)
	} else {
		lane.runLanes(t, raised, 1)
		var wire []byte
		if err := lane.db.Raw(`SELECT signed_transaction_bytes FROM evm_nonce_gap_fills WHERE id = ?`, requested.ID).
			Row().Scan(&wire); err != nil {
			t.Fatal(err)
		}
		first = new(types.Transaction)
		if err := first.UnmarshalBinary(wire); err != nil {
			t.Fatal(err)
		}
	}
	lane.land(t, raised, first, again)
	t.Logf("the first payout: %+v; the second: %s", loadReorgedPayout(t, lane.db, lane.withdrawalID, lane.payoutHash),
		lane.statusOf(t, repeat))
	if paid := lane.standing(t, lane.payoutTx, again); paid != 1 {
		t.Errorf("the destination was paid %d times 2.5, want once", paid)
	}
}

// A payout confirmed on the transfer a person sent by hand at nonce 1, after an outside transaction took its nonce 0.
func seedPaidByHandLane(t *testing.T, followed uint64) (consumedNonceLane, *types.Transaction) {
	t.Helper()
	lane := seedConsumedNonceLane(t)
	lane.nameTheTreasuryWallet(t)
	lane.followReorgs(t, followed)
	key, err := crypto.HexToECDSA(strings.Repeat("1", 64))
	if err != nil {
		t.Fatal(err)
	}
	byHand, err := types.SignTx(types.NewTx(&types.LegacyTx{
		Nonce: 1, GasPrice: big.NewInt(2_000_000_000), Gas: 21_000, To: lane.payoutTx.To(), Value: lane.payoutTx.Value(),
	}), types.LatestSignerForChainID(big.NewInt(evmLaneChainID)), key)
	if err != nil {
		t.Fatal(err)
	}
	lane.land(t, followed, byHand)
	lane.grow(t, 26)
	drainTo(t, lane.db, lane.bundle, lane.blockchainID, 27)
	lane.runLanes(t, followed, 2)
	if _, err := opstest.PaidBy(t, lane.db, lane.withdrawalID, strings.ToLower(byHand.Hash().Hex())); err != nil {
		t.Fatalf("premise: confirm the payout on the transfer by hand: %v", err)
	}
	return lane, byHand
}

// A deep reorg takes both, and the next payout waits at nonce 2. The fill takes nonce 0 from the payout's own bytes and
// is refused the transfer's nonce 1, so the customer is paid once.
func TestAFillAfterADeepReorgLeavesThePaymentByHandItsNonce(t *testing.T) {
	t.Parallel()
	const followed, raised = 2, 12
	lane, byHand := seedPaidByHandLane(t, followed)
	var assetID uuid.UUID
	if err := lane.db.Raw(`SELECT chain_asset_id FROM withdrawals WHERE id = ?`, lane.withdrawalID).Row().
		Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	next := lane.sendPayout(t, assetID, followed)
	lane.reorgPastDepth(t, raised)
	_, err := opstest.FillNonceGap(t, lane.db, next, 1)
	opstest.RequireRefusal(t, err, ops.GapFillPaymentReorged, "the fill of the transfer's nonce")
	if _, err := opstest.FillNonceGap(t, lane.db, next, 0); err != nil {
		t.Fatalf("nonce 0 is empty and the payout's own bytes may land at it; Fill empty nonce answers %v", err)
	}
	lane.runLanes(t, raised, 1)
	var wire []byte
	if err := lane.db.Raw(`SELECT signed_transaction_bytes FROM evm_nonce_gap_fills`).Row().Scan(&wire); err != nil {
		t.Fatal(err)
	}
	fill := new(types.Transaction)
	if err := fill.UnmarshalBinary(wire); err != nil {
		t.Fatal(err)
	}
	lane.land(t, raised, fill, byHand, lane.signedBytes(t, next))
	if status := lane.statusOf(t, next); status != "confirmed" || lane.standing(t, byHand) != 1 {
		t.Errorf("the next payout is %s and the transfer by hand stands %d times, want confirmed and once", status,
			lane.standing(t, byHand))
	}
}

// A deep reorg takes both; the payout's own bytes land at 0, and the transfer lands again behind them.
func TestAPayoutPaidByHandWhoseOwnBytesLandAfterADeepReorgIsNamed(t *testing.T) {
	t.Parallel()
	const followed, raised = 2, 12
	lane, byHand := seedPaidByHandLane(t, followed)
	lane.reorgPastDepth(t, raised)
	if status := lane.statusOf(t, lane.withdrawalID); status != "confirmed" || lane.standing(t, byHand) != 0 {
		t.Fatalf("premise: the payout is %s with its transfer standing %d times, want confirmed on a reverted one", status,
			lane.standing(t, byHand))
	}
	lane.land(t, raised, lane.payoutTx, byHand)
	if paid := lane.standing(t, lane.payoutTx, byHand); paid != 2 {
		t.Fatalf("premise: %d of the two transfers stand, want both", paid)
	}
	var incidents int
	if err := lane.db.Raw(`SELECT count(*) FROM treasury_incidents AS named JOIN chain_transactions AS landed
		ON landed.id = named.chain_transaction_id WHERE lower(landed.tx_hash) = lower(?)`, lane.payoutHash).Row().
		Scan(&incidents); err != nil {
		t.Fatal(err)
	}
	if incidents == 0 {
		t.Error("the payout was paid twice, by its own bytes and by hand, and no treasury incident names the second payment")
	}
}

// The payment by hand is mined again after a deep reorg. If it pays, nothing is said. If it fails, the customer was paid
// nothing and an incident names it: once nothing the payout signed can land, a person ends it, and the merchant is told.
// Until then an equal payout waits; after a landing of the payout's own that a reorg took, until a person sends it.
// Unless the payout's own bytes paid first and stand: then only that landing is named. No Count waits, since the reorg
// gave the payment's money back.
func TestAPaymentByHandThatLandsAgainAndFailsIsNamed(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		own    string // what the payout's own bytes did first; none: the cancel held their nonce again
		status uint64
		named  string
		answer string // It was not paid, at once
		held   bool   // an equal payout, made then, on a treasury nobody counted
		later  string // and once no followed reorg can turn what happened, when a person ends the first one
	}{
		"it pays": {status: types.ReceiptStatusSuccessful, named: "none", answer: ops.FailPayoutStands},
		"it fails": {status: types.ReceiptStatusFailed, named: "confirmed_payout_failed 2.5",
			answer: ops.FailPayoutPaymentReorged, held: true, later: "broadcast"},
		"it fails, the payout's own had paid": {own: "paid", status: types.ReceiptStatusFailed,
			named: "failed_payout_landed -2.5", answer: ops.FailPayoutPaidAfterThePoint, held: true},
		"it fails, a reorg took the payout's own": {own: "paid and lost", status: types.ReceiptStatusFailed,
			named:  "confirmed_payout_failed 2.5,failed_payout_landed -2.5",
			answer: ops.FailPayoutPaidAfterThePoint, held: true, later: "queued"},
		"both fail": {own: "failed", status: types.ReceiptStatusFailed, named: "confirmed_payout_failed 2.5",
			answer: ops.FailPayoutPaymentReorged},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const followed, raised = 2, 12
			lane, byHand := seedPaidByHandLane(t, followed)
			var assetID uuid.UUID
			if err := lane.db.Raw(`SELECT chain_asset_id FROM withdrawals WHERE id = ?`, lane.withdrawalID).Row().
				Scan(&assetID); err != nil {
				t.Fatal(err)
			}
			lane.reorgPastDepth(t, raised)
			switch tc.own {
			case "failed":
				lane.landAs(t, raised, lane.payoutTx, types.ReceiptStatusFailed)
			case "paid":
				lane.land(t, raised, lane.payoutTx)
			case "paid and lost":
				lane.land(t, raised, lane.payoutTx)
				lane.node.forkFrom(lane.node.head-2, lane.node.head+1)
				drainTo(t, lane.db, lane.bundle, lane.blockchainID, int64(lane.node.head)+1) //nolint:gosec // G115: a test's height
				if lane.standing(t, lane.payoutTx) != 0 {
					t.Fatal("premise: the second reorg left the payout's own transaction standing")
				}
				fallthrough
			default:
				lane.land(t, raised, lane.cancel)
			}
			lane.landAs(t, raised, byHand, tc.status)
			var named string
			var waits bool
			if err := lane.db.Raw(`SELECT COALESCE((SELECT string_agg(kind || ' ' || trim_scale(amount), ',' ORDER BY kind)
				FROM treasury_incidents), 'none'), (SELECT `+outbound.PayoutOffChain("blockchain_id", "chain_asset_id")+`)
				FROM withdrawals WHERE id = ?`, lane.withdrawalID).Row().Scan(&named, &waits); err != nil {
				t.Fatal(err)
			}
			if status := lane.statusOf(t, lane.withdrawalID); status != "confirmed" || named != tc.named || waits {
				t.Errorf("the payout is %s, the incidents are %s, and the Count waits: %v; want confirmed, %s, and no wait",
					status, named, waits, tc.named)
			}
			_, err := opstest.Fail(t, lane.db, lane.withdrawalID)
			opstest.RequireRefusal(t, err, tc.answer, "right after the landing")
			// The lane sends nothing yet: the treasury's outside transactions are not deep. The hold itself is asked.
			repeat := lane.sendPayout(t, assetID, raised)
			var held bool
			if err := lane.db.Raw(`SELECT NOT `+sqlfrag.NoRepeatHold("withdrawal")+` FROM withdrawals AS withdrawal WHERE id = ?`,
				repeat).Row().Scan(&held); err != nil || held != tc.held {
				t.Errorf("an equal payout is held: %v (%v), want %v", held, err, tc.held)
			}
			if tc.later == "" {
				return
			}
			lane.grow(t, lane.node.head+raised)
			drainTo(t, lane.db, lane.bundle, lane.blockchainID, int64(lane.node.head)+1) //nolint:gosec // G115: a test's height
			lane.runLanes(t, raised, 2)
			if _, err := opstest.Fail(t, lane.db, lane.withdrawalID, lane.payoutHash); err != nil {
				t.Fatalf("once nothing it signed can land, It was not paid answers %v", err)
			}
			var told int
			if err := lane.db.Raw(`SELECT count(*) FROM outbox_events WHERE aggregate_id = ? AND event_type = 'payout.failed'`,
				lane.withdrawalID.String()).Row().Scan(&told); err != nil || told != 1 {
				t.Errorf("the merchant was told %d times (%v), want once", told, err)
			}
			lane.sendQueued(t, raised)
			if status := lane.statusOf(t, repeat); status != tc.later {
				t.Errorf("once the first payout is ended the equal one is %s, want %s", status, tc.later)
			}
		})
	}
}

// One payment by hand for payouts in several coins lands again and fails, or lands once a person had ended them: each
// coin gets an incident of its own, which payout_held_by reads by coin.
func TestAPaymentByHandForSeveralCoinsIsNamedInEach(t *testing.T) {
	t.Parallel()
	for kind, tc := range map[string]struct {
		others string // how the payouts in two other coins ended; the lane's own stays confirmed
		status uint64
		named  int
	}{
		"confirmed_payout_failed": {others: `{}`, status: types.ReceiptStatusFailed, named: 3},
		"failed_payout_landed": {others: `{"status": "failed", "failure_code": "failed_by_operator", "failure_message": "x"}`,
			status: types.ReceiptStatusSuccessful, named: 2},
	} {
		t.Run(kind, func(t *testing.T) {
			t.Parallel()
			const followed, raised = 2, 12
			lane, byHand := seedPaidByHandLane(t, followed)
			lane.reorgPastDepth(t, raised)
			lane.land(t, raised, lane.cancel)
			at := lane.node.head + 1
			lane.grow(t, at)
			lane.node.mineTreasuryTransaction(at, byHand)
			lane.node.receipt.Status = tc.status
			drainTo(t, lane.db, lane.bundle, lane.blockchainID, int64(at)+1) //nolint:gosec // G115: a test's height
			// In a block and not confirmed yet: its transfers in the other coins, which the lane's decoder does not know.
			for _, other := range []uuid.UUID{uuid.New(), uuid.New()} {
				copied := func(table, change, from string, values ...any) {
					testutil.WithTriggersDisabled(t, lane.db, table, func(tx *gorm.DB) {
						testutil.MustExec(t, tx, `INSERT INTO `+table+` SELECT (jsonb_populate_record(copied, `+change+`)).*
							FROM `+table+` AS copied WHERE `+from, values...)
					})
				}
				copied("chain_assets", `jsonb_build_object('id', ?::uuid, 'standard', 'evm_erc20', 'asset_key', ?::text)`,
					`blockchain_id = ? AND standard = 'native'`, other, other, lane.blockchainID)
				copied("withdrawals", `jsonb_build_object('id', gen_random_uuid(), 'external_id', ?::text,
					'chain_asset_id', ?::uuid) || ?::jsonb`, `id = ?`, other, other, tc.others, lane.withdrawalID)
				copied("chain_effects", `jsonb_build_object('id', gen_random_uuid(), 'chain_asset_id', ?::uuid,
					'effect_key', effect_key || ?::text, 'effect_index', hashtext(effect_key || ?::text) & 1073741823)`,
					`abs(amount) = 2.5 AND chain_asset_id = (SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native')
					 AND event_id IN (SELECT event.id FROM chain_events AS event JOIN chain_transactions AS landed
					   ON landed.id = event.chain_transaction_id WHERE landed.tx_hash = lower(?) AND event.status = 'canonical')`,
					other, other, other, lane.blockchainID, byHand.Hash().Hex())
			}
			lane.grow(t, at+2)
			drainTo(t, lane.db, lane.bundle, lane.blockchainID, int64(at)+3) //nolint:gosec // G115: a test's height
			lane.runLanes(t, raised, 3)
			var named int
			if err := lane.db.Raw(`SELECT count(DISTINCT chain_asset_id) FROM treasury_incidents WHERE kind = ?`, kind).
				Row().Scan(&named); err != nil || named != tc.named {
				t.Errorf("the payment is named in %d coins (%v), want %d", named, err, tc.named)
			}
			// FailedPayoutLanded's query lists each ended payout once, beside its own coin's incident.
			query := strings.TrimSuffix(strings.TrimSpace(testutil.DocsQuery(t, "operate/alerts/payouts.md",
				"SELECT incident.id, incident.blockchain_id, landed.tx_hash, payout.withdrawal_id")), ";")
			var rows, payouts int
			if err := lane.db.Raw(`SELECT count(*), count(DISTINCT withdrawal_id) FROM (`+query+`) AS listed`).Row().
				Scan(&rows, &payouts); err != nil || rows != payouts || kind == "failed_payout_landed" && rows != tc.named {
				t.Errorf("the guide's query lists %d rows of %d ended payouts (%v), want one for each", rows, payouts, err)
			}
		})
	}
}

// A reorg takes the payment by hand, and the next payout takes its nonce. Once no followed reorg can undo that, a person
// ends the payout as not paid, and of two who press at once one does: the ledger, which had the money back with the
// reorg, does not move, the merchant is told once, and the payout that pays the debt again is the only one that lands.
func TestAPayoutWhosePaymentLostItsNonceIsPaidByTheNextOne(t *testing.T) {
	t.Parallel()
	const followed, raised = 2, 12
	lane, byHand := seedPaidByHandLane(t, followed)
	var assetID uuid.UUID
	if err := lane.db.Raw(`SELECT chain_asset_id FROM withdrawals WHERE id = ?`, lane.withdrawalID).Row().
		Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	books := func() (read string) {
		t.Helper()
		if err := lane.db.Raw(`SELECT
			(SELECT trim_scale(sum(CASE direction WHEN 'credit' THEN amount ELSE -amount END)) FROM ledger_postings) ||
			' told ' || (SELECT count(*) FROM outbox_events WHERE aggregate_id = ? AND event_type = 'payout.failed')`,
			lane.withdrawalID.String()).Row().Scan(&read); err != nil {
			t.Fatal(err)
		}
		return read
	}
	lane.reorgPastDepth(t, raised)
	if got := books(); got != "1000 told 0" {
		t.Fatalf("premise: the reorg leaves the ledger at %s, want the payment given back", got)
	}
	next := lane.sendPayout(t, assetID, raised)
	taker := lane.signedBytes(t, next)
	if taker.Nonce() != byHand.Nonce() {
		t.Fatalf("premise: the next payout is signed at nonce %d, want the payment's %d", taker.Nonce(), byHand.Nonce())
	}
	// The runbook's list of what can pay the debt, the highest nonce first.
	var listed []struct {
		TxHash string `gorm:"column:tx_hash"`
		Nonce  uint64 `gorm:"column:nonce"`
	}
	if err := lane.db.Raw(strings.NewReplacer("<withdrawal id>", lane.withdrawalID.String(), "<new withdrawal id>",
		next.String()).Replace(testutil.DocsQuery(t, "operate/alerts/payouts.md", "-- What can pay the debt"))).
		Scan(&listed).Error; err != nil || len(listed) != 3 || listed[0].Nonce != 1 || listed[1].Nonce != 1 ||
		listed[2].Nonce != 0 || !strings.EqualFold(listed[2].TxHash, lane.payoutHash) {
		t.Errorf("the runbook lists %+v (%v), want the payment and the next payout at 1, then the payout's own at 0", listed, err)
	}
	requested, err := opstest.FillNonceGap(t, lane.db, next, 0)
	if err != nil {
		t.Fatal(err)
	}
	lane.runLanes(t, raised, 1)
	var wire []byte
	if err := lane.db.Raw(`SELECT signed_transaction_bytes FROM evm_nonce_gap_fills WHERE id = ?`, requested.ID).Row().
		Scan(&wire); err != nil {
		t.Fatal(err)
	}
	fill := new(types.Transaction)
	if err := fill.UnmarshalBinary(wire); err != nil {
		t.Fatal(err)
	}
	lane.land(t, raised, fill, taker)
	_, err = opstest.Fail(t, lane.db, lane.withdrawalID)
	opstest.RequireRefusal(t, err, ops.FailPayoutPaymentReorged, "while a followed reorg can take the next payout")
	lane.grow(t, lane.node.head+raised)
	drainTo(t, lane.db, lane.bundle, lane.blockchainID, int64(lane.node.head)+1) //nolint:gosec // G115: a test's height
	lane.runLanes(t, raised, 2)
	before := books()
	presses := make(chan error, 2)
	for range 2 {
		go func() {
			_, err := opstest.Fail(t, lane.db, lane.withdrawalID)
			presses <- err
		}()
	}
	first, second := <-presses, <-presses
	if first != nil {
		first, second = second, first
	}
	if first != nil {
		t.Fatalf("It was not paid, pressed twice at once, answers %v and %v", first, second)
	}
	opstest.RequireRefusal(t, second, ops.PayoutEnded, "the other press")
	if after := books(); after != strings.Replace(before, "told 0", "told 1", 1) {
		t.Errorf("the ledger went from %s to %s, want it unmoved and the merchant told once", before, after)
	}
	again := lane.signedBytes(t, lane.sendPayout(t, assetID, raised))
	lane.land(t, raised, again)
	if paid := lane.standing(t, lane.payoutTx, byHand, again); paid != 1 {
		t.Errorf("the debt was paid %d times, want once", paid)
	}
	// A reorg deeper still gives the payment its nonce back, and it lands after all: an incident says so, the runbook's
	// query lists it, and the merchant's next payout of this debt waits for a person.
	const deepest = 200
	lane.followReorgs(t, deepest)
	lane.node.forkFrom(18, lane.node.head+3)
	for range 3 {
		drainTo(t, lane.db, lane.bundle, lane.blockchainID, int64(lane.node.head)+1) //nolint:gosec // G115: a test's height
	}
	lane.runLanes(t, deepest, 3)
	lane.land(t, deepest, fill, byHand, again)
	if paid := lane.standing(t, byHand, again); paid != 2 {
		t.Fatalf("premise: %d of the two payments stand, want both", paid)
	}
	var named []struct {
		TxHash string    `gorm:"column:tx_hash"`
		Payout uuid.UUID `gorm:"column:withdrawal_id"`
	}
	if err := lane.db.Raw(testutil.DocsQuery(t, "operate/alerts/payouts.md",
		"SELECT incident.id, incident.blockchain_id, landed.tx_hash")).Scan(&named).Error; err != nil {
		t.Fatalf("run the runbook's query: %v", err)
	}
	if len(named) != 1 || !strings.EqualFold(named[0].TxHash, byHand.Hash().Hex()) || named[0].Payout != lane.withdrawalID {
		t.Errorf("the debt was paid twice and the runbook's query lists %+v, want the payment and its payout", named)
	}
	var held bool
	if err := lane.db.Raw(`SELECT public.payout_repeats_outflow(?)`,
		seedEVMWithdrawal(t, lane.db, lane.blockchainID, assetID)).Row().Scan(&held); err != nil || !held {
		t.Errorf("one more payout of this debt is held: %v, %v; want held", held, err)
	}
}
