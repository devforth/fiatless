package bitcoinoutbound

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	bitcoinlive "fiatless/internal/chainsync/bitcoin/live"
	"fiatless/internal/confirmationworker"

	"github.com/google/uuid"
)

// G2 item 7: every Bitcoin interruption continued to TERMINAL ACCOUNTING.
//
// The lane's interruption cases were each proved to the state they reach —
// recovered, requeued, resent — and stopped there. A status is not an ending.
// What a payment owes at the end is a ledger: the holds consumed or released,
// the coins spent or handed back, and a settlement posting for every root it
// actually cost. Two of these cases stopped at "broadcast", which is the point
// where the money has left and NOTHING about the accounting has happened yet;
// a lane that lost the settlement from there would have left every one of those
// tests green.
//
// Exhaustion and a confirmed conflicting spend are deliberately absent: both
// already end at their own terminal accounting next door, holding everything,
// because a signed Bitcoin transaction never expires and neither case may
// decide an outcome. Adding them here would restate that, not extend it.

// terminalAccounting is the whole ledger position of one withdrawal, read back
// from the tables that own it rather than from the lane's own bookkeeping.
type terminalAccounting struct {
	Status         string `gorm:"column:status"`
	SettlementRows int64  `gorm:"column:settlement_rows"`
	ActiveHolds    int64  `gorm:"column:active_holds"`
	ConsumedHolds  int64  `gorm:"column:consumed_holds"`
	CoinsSpent     int64  `gorm:"column:coins_spent"`
	CoinsAvailable int64  `gorm:"column:coins_available"`
	CoinsReserved  int64  `gorm:"column:coins_reserved"`
	OpenCases      int64  `gorm:"column:open_cases"`
	SignedIntents  int64  `gorm:"column:signed_intents"`
}

// settledAccounting is what a Bitcoin payment that actually left looks like when
// its story is over: two settlement roots, every hold consumed, the coin gone,
// no operator case, and exactly one signed transaction — because a second one
// over the same coins is a second payment the network could take.
func settledAccounting() terminalAccounting {
	return terminalAccounting{
		Status: "confirmed", SettlementRows: 2,
		ActiveHolds: 0, ConsumedHolds: 2,
		CoinsSpent: 1, CoinsAvailable: 0, CoinsReserved: 0,
		OpenCases: 0, SignedIntents: 1,
	}
}

func (f *outboundFixture) terminalAccounting(t *testing.T) terminalAccounting {
	t.Helper()
	var got terminalAccounting
	if err := f.db.Raw(`
		SELECT withdrawal.status,
		       (SELECT count(*) FROM project_asset_postings posting
		         WHERE posting.withdrawal_id = withdrawal.id
		           AND posting.source_type = 'withdrawal_settlement') AS settlement_rows,
		       (SELECT count(*) FROM withdrawal_reservations hold
		         WHERE hold.withdrawal_id = withdrawal.id
		           AND hold.status = 'active') AS active_holds,
		       (SELECT count(*) FROM withdrawal_reservations hold
		         WHERE hold.withdrawal_id = withdrawal.id
		           AND hold.status = 'consumed') AS consumed_holds,
		       (SELECT count(*) FROM bitcoin_utxos coin
		         WHERE coin.blockchain_id = withdrawal.blockchain_id
		           AND coin.status = 'spent') AS coins_spent,
		       (SELECT count(*) FROM bitcoin_utxos coin
		         WHERE coin.blockchain_id = withdrawal.blockchain_id
		           AND coin.status = 'available') AS coins_available,
		       (SELECT count(*) FROM bitcoin_utxos coin
		         WHERE coin.blockchain_id = withdrawal.blockchain_id
		           AND coin.status = 'reserved') AS coins_reserved,
		       (SELECT count(*) FROM outbound_reconciliation_cases reorg
		         WHERE reorg.withdrawal_id = withdrawal.id
		           AND reorg.status <> 'resolved') AS open_cases,
		       (SELECT count(*) FROM bitcoin_transaction_intents intent
		         WHERE intent.withdrawal_id = withdrawal.id) AS signed_intents
		  FROM withdrawals withdrawal WHERE withdrawal.id = ?
	`, f.withdrawalID).Scan(&got).Error; err != nil {
		t.Fatalf("read the terminal accounting: %v", err)
	}
	return got
}

// TestACrashAfterSendingReachesTerminalAccounting continues the crash case.
//
// TestACrashAfterSendingIsRecovered proves the recovery resends the exact bytes
// and leaves the withdrawal `broadcast`. That is the moment the money is gone
// and the ledger still says it is held. Everything after it — the chain taking
// the coin, the holds becoming postings — had no coverage on this path at all.
func TestACrashAfterSendingReachesTerminalAccounting(t *testing.T) {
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
	// The crash is the absence of a Broadcast call.
	f.awaitLapsedLease(t)

	node := &captureNode{}
	if err := f.worker(t, node, &stubFees{rate: 10}).
		ProcessNext(context.Background()); err != nil {
		t.Fatalf("recover the stranded send: %v", err)
	}
	if !bytes.Equal(node.wire, prepared.SignedTransactionBytes()) {
		t.Fatal("the recovery sent bytes other than the ones that were signed")
	}

	// And the chain takes it, which is where the accounting starts.
	f.observeSpend(t, prepared.TxID, []string{"0x" + nonPalindromicTxID + ":0"})
	if err := f.store.SettleNext(context.Background(), "settler"); err != nil {
		t.Fatalf("settle the recovered withdrawal: %v", err)
	}

	if got := f.terminalAccounting(t); got != settledAccounting() {
		t.Fatalf("a recovered crash ends at %+v, want %+v", got, settledAccounting())
	}
}

// TestARejectedSendReachesTerminalAccounting continues the rejection case.
//
// A rejected send requeues and keeps the coins, which is right — and is where
// the existing test stops. The withdrawal is then re-signed over the SAME coins,
// sent again, and lands, and that ending had no accounting behind it either.
//
// The signed-intent count is the load-bearing assertion here rather than a
// tidiness one: a re-signing that produced a SECOND live intent over the same
// coins would be two transactions the network is free to choose between.
func TestARejectedSendReachesTerminalAccounting(t *testing.T) {
	f := newOutboundFixture(t)
	f.fund(t, "0x"+nonPalindromicTxID, 0, 900_000)

	first := f.claim(t)
	rejected, err := f.store.PrepareSignedTransaction(
		context.Background(), first.Lease, f.signer, f.request())
	if err != nil {
		t.Fatalf("first prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), rejected, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendRejected, "node-1", nil
		}); err != nil {
		t.Fatalf("reject the first send: %v", err)
	}
	if got := f.scalar(t, `SELECT status FROM withdrawals WHERE id = ?`,
		f.withdrawalID); got != "queued" {
		t.Fatalf("a rejected send left the withdrawal %q, want queued", got)
	}

	// The retry bumps the fee, and it has to: re-signing the same coins at the
	// same rate produces byte-identical bytes, and
	// uq_signed_transaction_intents_network_bytes refuses to record one signed
	// transaction twice. That is the right refusal — two rows for one set of
	// bytes would let the lane believe it had two independent attempts in flight.
	second := f.claim(t)
	bumped := f.request()
	bumped.FeeRateSatPerVByte = 15
	accepted, err := f.store.PrepareSignedTransaction(
		context.Background(), second.Lease, f.signer, bumped)
	if err != nil {
		t.Fatalf("second prepare: %v", err)
	}
	if _, err := f.store.Broadcast(context.Background(), accepted, 0,
		func(context.Context, []byte) (SendOutcome, string, error) {
			return SendAccepted, "node-1", nil
		}); err != nil {
		t.Fatalf("accept the second send: %v", err)
	}

	f.observeSpend(t, accepted.TxID, []string{"0x" + nonPalindromicTxID + ":0"})
	if err := f.store.SettleNext(context.Background(), "settler"); err != nil {
		t.Fatalf("settle the re-signed withdrawal: %v", err)
	}

	want := settledAccounting()
	// Two signings happened, and both are recorded: the rejected one is closed
	// rather than erased, because "offered and refused" has to stay
	// distinguishable from "never offered".
	want.SignedIntents = 2
	if got := f.terminalAccounting(t); got != want {
		t.Fatalf("a re-signed rejection ends at %+v, want %+v", got, want)
	}
}

// TestACrashedConsolidationReachesTerminalAccounting continues the sweep's own
// crash case all the way into the ledger.
//
// TestACrashedConsolidationResendsItsExactBytes stops at run status `broadcast`.
// A consolidation that resends correctly and then never settles is the worst
// shape this lane has: the deposits are debited from the projects and the
// treasury is credited nothing, so the principal leaves the ledger entirely with
// no error anywhere.
func TestACrashedConsolidationReachesTerminalAccounting(t *testing.T) {
	fixture := newOutboundFixture(t)
	fixture.fundDeposit(t, 21, "0x"+strings.Repeat("a1", 32), 0, 400_000)
	fixture.fundDeposit(t, 22, "0x"+strings.Repeat("b2", 32), 0, 600_000)

	settings := fixture.sweepSettings()
	node := &probeNode{db: fixture.db}
	worker := fixture.sweepWorker(t, node, &stubFees{rate: 10})
	if err := worker.OpenSweep(context.Background(), fixture.sweepNetwork(), settings); err != nil {
		t.Fatalf("open a sweep: %v", err)
	}
	run, err := fixture.store.ClaimSweep(
		context.Background(), "sweep-worker", []uuid.UUID{fixture.blockchainID}, time.Hour)
	if err != nil {
		t.Fatalf("claim the consolidation: %v", err)
	}
	prepared, err := fixture.store.PrepareSweep(
		context.Background(), *run, fixture.sweepSigner(t), 10, SweepPolicy{
			MinimumSweepSat: settings.MinimumSweepSat, CoinLeaseDuration: time.Hour,
			ProviderID: "bitcoin-core",
		})
	if err != nil {
		t.Fatalf("prepare the consolidation: %v", err)
	}
	// Read before the chain takes them: ingestion moves these coins to `spent`.
	coins := fixture.reservedCoins(t)
	fixture.lapseSweepLease(t, run.ID)

	if err := worker.SweepNext(context.Background(), settings); err != nil {
		t.Fatalf("recover the stranded consolidation send: %v", err)
	}
	if !bytes.Equal(node.wire, prepared.SignedBytes()) {
		t.Fatal("the recovery sent bytes other than the ones that were signed")
	}

	var txid string
	var inputTotalSat, treasurySat, feeSat int64
	if err := fixture.db.Raw(`
		SELECT txid, input_total_sat, treasury_sat, fee_sat
		  FROM bitcoin_sweep_intents WHERE blockchain_id = ?
	`, fixture.blockchainID).Row().Scan(
		&txid, &inputTotalSat, &treasurySat, &feeSat); err != nil {
		t.Fatalf("read the consolidation intent: %v", err)
	}
	if inputTotalSat != treasurySat+feeSat {
		t.Fatalf("the recovered intent does not balance: %d in, %d out, %d fee",
			inputTotalSat, treasurySat, feeSat)
	}

	fixture.observeConsolidation(t, txid, coins, treasurySat, feeSat)
	if err := worker.LinkSweeps(context.Background(), settings); err != nil {
		t.Fatalf("link the recovered consolidation: %v", err)
	}
	processor, err := confirmationworker.NewProcessor(fixture.db, "sweep-crash-terminal")
	if err != nil {
		t.Fatalf("compose the confirmation processor: %v", err)
	}
	if err := processor.ProcessNext(
		context.Background(), fixture.blockchainID, bitcoinlive.Stream); err != nil {
		t.Fatalf("materialise the recovered consolidation: %v", err)
	}

	assertConsolidationPostings(t, fixture, txid, coins, treasurySat, feeSat)

	// Replaying the confirmation must not post twice. A recovered send has been
	// through the lane once already, which is exactly when a second claim is
	// most plausible.
	for pass := 0; pass < 2; pass++ {
		if err := processor.ProcessNext(
			context.Background(), fixture.blockchainID, bitcoinlive.Stream,
		); err != nil && !errors.Is(err, confirmationworker.ErrNoTransaction) {
			t.Fatalf("replay pass %d: %v", pass, err)
		}
	}
	assertConsolidationPostings(t, fixture, txid, coins, treasurySat, feeSat)

	// One signed consolidation, still. Recovery re-sends; it never re-signs.
	if got := fixture.scalar(t, `
		SELECT count(*)::text FROM bitcoin_sweep_intents WHERE blockchain_id = ?
	`, fixture.blockchainID); got != "1" {
		t.Fatalf("%s consolidations were signed for one run", got)
	}
}
