package bitcoinoutbound

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Scanning, reverting and settling a payout's versions, as the scanner and the lane run them: as fiatless_runtime.
// Competing blocks take either version: the payout stays broadcast on the one it records and settles by the one that lands.
func TestAPayoutKeepsItsRecordedVersionWhicheverAReorgTakes(t *testing.T) {
	t.Parallel()
	for name, reverted := range map[string]int{"the other version": 0, "the recorded version": 1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			first, second := f.twoVersions(t)
			versions := []PreparedTransaction{first, second}
			if err := f.rewind(t, f.detectedIn(t, 20, versions[reverted].TxID)); err != nil {
				t.Fatalf("reverting it failed, which halts the chain: %v", err)
			}
			if got, want := f.reorgState(t), "broadcast tx="+second.TxID+" off_chain=false account=active"; got != want {
				t.Fatalf("after the reorg the payout is %q, want %q", got, want)
			}
			landed := versions[1-reverted].TxID
			f.observeSpend(t, landed, []string{nonPalindromicTxID + ":0"})
			f.settleAsRuntime(t)
			if got, want := f.reorgState(t), "confirmed tx="+landed+" off_chain=false account=active"; got != want {
				t.Fatalf("after the other version landed the payout is %q, want %q", got, want)
			}
			// The merchant sees the payout end by the version that landed.
			api, err := repositories.NewSQLExternalAPIStore(f.db, []uuid.UUID{f.blockchainID}, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			record, err := api.GetWithdrawal(context.Background(), f.withdrawalID)
			if err != nil || record.TxHash == nil {
				t.Fatalf("read the payout as the API does: %+v, %v", record, err)
			}
			if got, want := string(record.Status)+" tx="+*record.TxHash, "confirmed tx="+landed; got != want {
				t.Fatalf("the API shows the payout as %q, want %q", got, want)
			}
		})
	}
}

// A reorg takes the block of a payout settled by either version: its books stay, its coin stays spent, so no other payout
// is offered it, and one with its own coin goes out. The other version lands, then the first again, then the other twice:
// once each confirms, the ledger holds what the chain does; while none is on chain, the settlement's debits stand, and no
// Count may book what the treasury holds.
func TestAReorgLeavesAPayoutSettledByEitherVersion(t *testing.T) {
	t.Parallel()
	for name, landed := range map[string]int{"the cheaper first": 0, "the dearer second": 1} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			f.openTreasuryBranch(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			first, second := f.twoVersions(t)
			versions := []PreparedTransaction{first, second}
			txID, other := versions[landed].TxID, versions[1-landed].TxID
			settled, onChain := f.landPayoutVersion(t, txID)
			f.drainConfirmations(t)
			f.ingest(t)
			f.settleAsRuntime(t)
			if got := f.ledgerBalance(t); got != onChain {
				t.Fatalf("premise: the ledger holds %s, want %s", got, onChain)
			}
			if err := f.rewind(t, settled); err != nil {
				t.Fatalf("reverting the settled version failed, which halts the chain: %v", err)
			}
			f.ingest(t)
			if got, want := f.reorgState(t), "confirmed tx="+txID+" off_chain=true account=active"; got != want {
				t.Fatalf("after the rewind the payout is %q, want %q", got, want)
			}
			if got := f.ledgerBalance(t) + "/" + f.countWaits(t); got != onChain+"/true" {
				t.Fatalf("off chain, the ledger and whether a Count waits are %s, want %s/true", got, onChain)
			}

			next := f.seedWithdrawal(t, "0.001")
			worker := f.worker(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10})
			nextState := func() string {
				t.Helper()
				if err := worker.ProcessNext(context.Background()); err != nil {
					t.Fatal(err)
				}
				return f.scalar(t, `SELECT status || '/' || attempt_count FROM withdrawals WHERE id = ?`, next)
			}
			if got := nextState(); got != "queued/0" {
				t.Fatalf("a payout behind the reorged one is %s, want it unsigned: the only coin is spent", got)
			}
			f.fund(t, nonPalindromicTxID, 1, 400_000)
			mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, next)
			if got := nextState(); got != "broadcast/1" {
				t.Fatalf("a payout with its own coin is %s, want it sent while the first is off chain", got)
			}

			replacing, otherOnChain := f.landPayoutVersion(t, other)
			if got, want := f.reorgState(t), "confirmed tx="+txID+" off_chain=false account=active"; got != want {
				t.Fatalf("after the other version landed the payout is %q, want %q", got, want)
			}
			if got := f.countWaits(t); got != "true" {
				t.Fatal("a Count may run before the other version confirmed: the ledger still holds the first one's fee")
			}
			f.drainConfirmations(t)
			f.ingest(t)
			if got := f.ledgerBalance(t) + "/" + f.countWaits(t); got != otherOnChain+"/false" {
				t.Fatalf("once the other version confirmed: %s, want %s/false", got, otherOnChain)
			}
			// The first version's revert projected once more changes nothing: the payout is on chain by the other one.
			if err := f.rewind(t, settled); err != nil {
				t.Fatal(err)
			}
			if got := f.ledgerBalance(t); got != otherOnChain {
				t.Fatalf("the taken version's revert projected again left %s, want %s", got, otherOnChain)
			}
			// A reading below its block: the treasury still held the coin there, and so does the count.
			if got := f.countedBelow(t, replacing); got != "1" {
				t.Fatalf("below the other version's block the treasury counts %s, want 1", got)
			}
			if err := f.store.SettleNext(context.Background(), "settler-1"); !errors.Is(err, ErrNothingToSettle) {
				t.Fatalf("settle the payout once more: %v", err)
			}
			for _, turn := range []struct {
				taken, landed uuid.UUID
				onChain       string
			}{{replacing, settled, onChain}, {settled, replacing, otherOnChain}, {replacing, replacing, otherOnChain}} {
				if err := f.rewind(t, turn.taken); err != nil {
					t.Fatalf("take the version that stands: %v", err)
				}
				if got := f.ledgerBalance(t) + "/" + f.countWaits(t); got != onChain+"/true" {
					t.Fatalf("while no version is on chain: %s, want the settlement's %s and the Count waiting", got, onChain)
				}
				f.landAgain(t, turn.landed)
				f.drainConfirmations(t)
				if got := f.ledgerBalance(t) + "/" + f.countWaits(t); got != turn.onChain+"/false" {
					t.Fatalf("once a version landed again: %s, want %s/false", got, turn.onChain)
				}
			}
			if got := f.scalar(t, `SELECT status FROM bitcoin_utxos WHERE txid = ? AND vout = 0`,
				nonPalindromicTxID); got != "spent" {
				t.Fatalf("the payout's coin is %s, want spent", got)
			}
		})
	}
}

// Two reorgs took both versions of a settled payout, and either may land again: a payout of more than the ledger holds
// beside it is refused, whatever the treasury's coins still hold.
func TestNoPayoutSpendsWhatASecondReorgLeftOffChain(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.openTreasuryBranch(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	first, second := f.twoVersions(t)
	for _, version := range []string{first.TxID, second.TxID} {
		landed, _ := f.landPayoutVersion(t, version)
		f.drainConfirmations(t)
		f.ingest(t)
		if version == first.TxID {
			f.settleAsRuntime(t)
		}
		if err := f.rewind(t, landed); err != nil {
			t.Fatal(err)
		}
	}
	f.withdrawalID = f.seedWithdrawal(t, "0.998")
	f.fund(t, nonPalindromicTxID, 1, 99_900_000)
	f.asRuntime(t, &stubNode{outcome: SendAccepted}, &stubFees{rate: 10}, func(worker *Worker) { f.cycles(t, worker, 1) })
	if got, want := f.outcome(t), "failed/1/insufficient_balance/insufficient_balance/0/0/0"; got != want {
		t.Fatalf("a payout of 0.998 beside the 0.99498 the ledger holds is %s, want it refused unsigned: %s", got, want)
	}
}

// The spend the ingester marked the payout's coin by is taken before the payout settled, and another version lands: the
// coin keeps its first spender, and the payout settles once by the version that confirmed.
func TestAPayoutSettlesByTheVersionThatLandedAfterItsCoinsFirstSpendWasTaken(t *testing.T) {
	t.Parallel()
	for _, taken := range []string{"its other version", "a spend it did not sign"} {
		t.Run(taken, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			f.openTreasuryBranch(t)
			f.fund(t, nonPalindromicTxID, 0, 900_000)
			first, second := f.twoVersions(t)
			var spend uuid.UUID
			if taken == "its other version" {
				spend, _ = f.landPayoutVersion(t, first.TxID)
			} else {
				spend = f.landSpend(t, foreignSpend,
					[]consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury, sats: 900_000}},
					[]treasuryOutput{{address: f.treasury, sats: 898_000}})
			}
			f.drainConfirmations(t)
			f.ingest(t)
			if err := f.rewind(t, spend); err != nil {
				t.Fatalf("take the coin's first spend: %v", err)
			}
			waits := func(what string) {
				t.Helper()
				if err := f.store.SettleNext(context.Background(), "settler-1"); !errors.Is(err, ErrNothingToSettle) {
					t.Fatalf("settle while %s: %v", what, err)
				}
			}
			waits("no version is on chain")
			_, onChain := f.landPayoutVersion(t, second.TxID)
			waits("the other version is still confirming")
			f.drainConfirmations(t)
			f.ingest(t)
			f.settleAsRuntime(t)
			held := f.scalar(t, `SELECT count(*)::text FROM withdrawal_reservations WHERE withdrawal_id = ?
				AND status = 'active'`, f.withdrawalID)
			if got, want := f.reorgState(t)+" ledger="+f.ledgerBalance(t)+" held="+held+" waits="+f.countWaits(t),
				"confirmed tx="+second.TxID+" off_chain=false account=active ledger="+onChain+" held=0 waits=false"; got != want {
				t.Fatalf("after the other version confirmed the payout is %q, want %q", got, want)
			}
			waits("it is settled")
		})
	}
}

// Every cycle looks for a payout to settle. Beside 3,000 settled ones, on statistics from before them, on none and on
// fresh ones, it reads each reservation's coin, versions and transactions by key.
func TestTheBitcoinSettlementReadsEachPayoutsVersionsByKey(t *testing.T) {
	t.Parallel()
	const settled = 3000
	f := newOutboundFixture(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	f.observeSpend(t, f.acceptedSend(t).TxID, []string{nonPalindromicTxID + ":0"})
	f.settleAsRuntime(t)
	mustExec(t, f.db, `ANALYZE`)
	testutil.SettledCopies(t, f.db, f.withdrawalID, settled)
	const hash = `(SELECT right(tx_hash, 64) FROM withdrawals WHERE id = md5('copy-w' || i)::uuid)`
	for _, copied := range []struct{ table, key, own string }{
		{"bitcoin_utxo_reservations", "withdrawal_id", `'id', md5('copy-r' || i)::uuid,
			'reservation_token', gen_random_uuid(), 'withdrawal_id', md5('copy-w' || i)::uuid`},
		{"bitcoin_transaction_intents", "withdrawal_id", `'signed_transaction_intent_id', md5('copy-i' || i)::uuid,
			'reservation_id', md5('copy-r' || i)::uuid, 'withdrawal_id', md5('copy-w' || i)::uuid, 'txid', ` + hash},
		{"bitcoin_utxos", "(SELECT withdrawal_id FROM bitcoin_utxo_reservations WHERE id = one.spent_by_reservation_id)",
			`'id', gen_random_uuid(), 'vout', 100 + i, 'spent_by_reservation_id', md5('copy-r' || i)::uuid,
			'spent_by_txid', ` + hash},
	} {
		testutil.WithTriggersDisabled(t, f.db, copied.table, func(tx *gorm.DB) {
			mustExec(t, tx, `INSERT INTO `+copied.table+`
				SELECT (jsonb_populate_record(one, jsonb_build_object(`+copied.own+`))).*
				  FROM `+copied.table+` AS one, generate_series(1, ?) AS i WHERE `+copied.key+` = ?`, settled, f.withdrawalID)
		})
	}
	f.withdrawalID = f.seedWithdrawal(t, "0.004")
	f.fund(t, nonPalindromicTxID, 1, 900_000)
	first, second := f.twoVersions(t)
	f.observeSpend(t, first.TxID, []string{nonPalindromicTxID + ":1"})
	if err := f.rewind(t, uuid.MustParse(f.scalar(t, `SELECT id::text FROM chain_transactions WHERE tx_hash = ?`,
		first.TxID))); err != nil {
		t.Fatal(err)
	}
	f.recordSpend(t, second.TxID, []string{nonPalindromicTxID + ":1"})

	tables := []string{"withdrawals", "bitcoin_utxo_reservations", "bitcoin_transaction_intents", "bitcoin_utxos",
		"chain_transactions"}
	for _, statistics := range []struct{ label, sql string }{
		{"from before the payouts", ""},
		{"none", `SELECT count(pg_clear_relation_stats('public', relname::text)) FROM pg_class
			WHERE relnamespace = 'public'::regnamespace AND relkind IN ('r', 'i')`},
		{"fresh", `ANALYZE`},
	} {
		if statistics.sql != "" {
			mustExec(t, f.db, statistics.sql)
		}
		if err := f.db.Transaction(func(tx *gorm.DB) error {
			before := testutil.RowsRead(t, tx, tables...)
			candidate, err := claimSettlement(tx)
			if err != nil {
				return err
			}
			read := testutil.RowsRead(t, tx, tables...) - before
			t.Logf("statistics %s: %d rows", statistics.label, read)
			if candidate.WithdrawalID != f.withdrawalID || candidate.SpentByTxID != second.TxID || read > 6*settled {
				t.Errorf("statistics %s: %+v from %d rows, want the payout by its version on chain beside %d settled",
					statistics.label, candidate, read, settled)
			}
			return nil
		}); err != nil {
			t.Fatalf("statistics %s: %v", statistics.label, err)
		}
	}
}

// The payout was settled on a transaction it did not sign. A reorg takes that one and the payout's own version lands:
// what it moved is debited once, and the paying transaction's landing again once.
func TestAPayoutsOwnVersionIsCountedAfterAReorgTookTheOneThatPaidIt(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.openTreasuryBranch(t)
	f.broadcastSigned(t, nonPalindromicTxID)
	own := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`, f.withdrawalID)
	spend := f.paidBy(t, paidElsewhere,
		[]consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury, sats: 900_000}}, 398_000)
	if _, err := f.settleSpent(t, true); err != nil {
		t.Fatalf("settle the payout on the spend that paid it: %v", err)
	}
	balances := []string{f.ledgerBalance(t)}
	take := func(transaction uuid.UUID) {
		t.Helper()
		if err := f.rewind(t, transaction); err != nil {
			t.Fatalf("take the block back: %v", err)
		}
		balances = append(balances, f.ledgerBalance(t))
	}
	take(spend)
	landed, onChain := f.landPayoutVersion(t, own)
	f.drainConfirmations(t)
	balances = append(balances, f.ledgerBalance(t))
	take(landed)
	f.landAgain(t, spend)
	f.drainConfirmations(t)
	balances = append(balances, f.ledgerBalance(t))
	if got, want := strings.Join(balances, ", "), "0.99498, 1, "+onChain+", 1, 0.99498"; got != want {
		t.Fatalf("the ledger read %s, want %s", got, want)
	}
}

// Another of the payout's versions confirms while the one it settled on stands: that one is still paid, so its debits stay.
func TestAStandingSettlementKeepsItsDebitsWhenAnotherVersionLands(t *testing.T) {
	t.Parallel()
	f := newOutboundFixture(t)
	f.openTreasuryBranch(t)
	f.fund(t, nonPalindromicTxID, 0, 900_000)
	first, second := f.twoVersions(t)
	_, onChain := f.landPayoutVersion(t, first.TxID)
	f.drainConfirmations(t)
	f.ingest(t)
	f.settleAsRuntime(t)
	f.landPayoutVersion(t, second.TxID)
	f.drainConfirmations(t)
	if got := f.ledgerBalance(t); got != onChain {
		t.Fatalf("the ledger holds %s, want the settled version's %s", got, onChain)
	}
}

// One of the payout's versions in a block, as the scanner stores it, and the treasury's balance once it confirms.
func (f *outboundFixture) landPayoutVersion(t *testing.T, txID string) (transaction uuid.UUID, treasury string) {
	t.Helper()
	var version struct {
		Destination             string
		RecipientSat, ChangeSat int64
		FeeSat                  int64
	}
	if err := f.db.Raw(`SELECT payout.destination_address AS destination, version.recipient_sat, version.change_sat,
		version.fee_sat FROM bitcoin_transaction_intents AS version JOIN withdrawals AS payout
		ON payout.id = version.withdrawal_id WHERE version.txid = ?`, txID).Scan(&version).Error; err != nil {
		t.Fatal(err)
	}
	transaction = f.landSpend(t, txID,
		[]consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury, sats: 900_000}},
		[]treasuryOutput{{address: version.Destination, sats: version.RecipientSat},
			{address: f.treasury, sats: version.ChangeSat}})
	mustExec(t, f.db, `UPDATE chain_transactions SET fee = ?::numeric, raw_fee = ? WHERE id = ?`,
		btcText(version.FeeSat), strconv.FormatInt(version.FeeSat, 10), transaction)
	return transaction, f.scalar(t, `SELECT trim_scale(1 - ?::numeric)::text`, btcText(version.RecipientSat+version.FeeSat))
}

// Whether a Count of the treasury's coin waits for a payout a reorg undid.
func (f *outboundFixture) countWaits(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `SELECT `+outbound.PayoutOffChain("?", "?")+`::text`, f.blockchainID, f.assetID)
}

// What the ledger counts at the treasury just below the transaction's block.
func (f *outboundFixture) countedBelow(t *testing.T, transaction uuid.UUID) string {
	t.Helper()
	var position int64
	if err := f.db.Raw(`SELECT inclusion_position - 1 FROM chain_transactions WHERE id = ?`, transaction).
		Row().Scan(&position); err != nil {
		t.Fatal(err)
	}
	evaluation, err := treasurycustody.Evaluate(f.db, confirmationworker.PostingPaths(), f.blockchainID, f.assetID,
		position, "")
	if err != nil || evaluation.Reason != "" {
		t.Fatalf("evaluate the treasury below the block: %+v, %v", evaluation, err)
	}
	return evaluation.TreasuryCounted.String()
}

// A reorg took the payout's block and another transaction took its coin: each door that ends the payout on that proof
// ends the items its lanes set aside.
func TestEachSpentCoinsDoorEndsTheSetAsideItemsOfAReorgedPayout(t *testing.T) {
	t.Parallel()
	for _, name := range []string{"failed", "confirmed"} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newOutboundFixture(t)
			f.broadcastSigned(t, nonPalindromicTxID)
			version := f.scalar(t, `SELECT tx_hash FROM withdrawals WHERE id = ?`, f.withdrawalID)
			if err := f.rewind(t, f.detectedIn(t, 20, version)); err != nil {
				t.Fatalf("revert the payout's transaction: %v", err)
			}
			spender, door := foreignSpend, func() error { _, err := f.failSpent(t, true); return err }
			if name == "confirmed" {
				spender, door = paidElsewhere, func() error { _, err := f.settleSpent(t, true); return err }
				f.paidBy(t, spender, []consolidationCoin{{outpoint: nonPalindromicTxID + ":0", address: f.treasury,
					sats: 900_000}}, 398_000)
			} else {
				f.observeSpend(t, spender, []string{nonPalindromicTxID + ":0"})
			}
			if _, err := f.store.ParkUnresolvableSigning(context.Background(), []uuid.UUID{f.blockchainID},
				"bitcoin-gate"); err != nil {
				t.Fatalf("park the payout: %v", err)
			}
			items := []quarantine.Item{
				{Lane: quarantine.Payout, ID: f.withdrawalID, BlockchainID: f.blockchainID},
				{Lane: quarantine.Reconciliation, BlockchainID: f.blockchainID, ID: uuid.MustParse(f.scalar(t,
					`SELECT id::text FROM outbound_reconciliation_cases WHERE withdrawal_id = ?`, f.withdrawalID))},
			}
			for _, item := range items {
				if err := quarantine.SetAside(f.db, item, "claim_refused SQLSTATE 23514"); err != nil {
					t.Fatal(err)
				}
			}
			if err := door(); err != nil {
				t.Fatalf("end the payout whose coin was taken: %v", err)
			}
			want := name + " tx=" + map[bool]string{true: spender, false: version}[name == "confirmed"] +
				" off_chain=false account=active"
			if got := f.reorgState(t); got != want {
				t.Fatalf("after the door the payout is %q, want %q", got, want)
			}
			for _, item := range items {
				if got := testutil.SetAsideState(t, f.db, item.Lane, item.ID); got != "none" {
					t.Errorf("the ended payout's %s item is still %s", item.Lane, got)
				}
			}
		})
	}
}

// Two versions of one payout over one coin: the first answer is lost, the dearer second is accepted.
func (f *outboundFixture) twoVersions(t *testing.T) (first, second PreparedTransaction) {
	t.Helper()
	for index, rate := range []int64{10, 40} {
		claimed := f.claim(t)
		request := f.request()
		request.FeeRateSatPerVByte = rate
		prepared, err := f.store.PrepareSignedTransaction(context.Background(), claimed.Lease, f.signer, request)
		if err != nil {
			t.Fatalf("prepare at %d sat/vB: %v", rate, err)
		}
		outcome, answer := SendAmbiguous, errors.New("post to node: context deadline exceeded")
		if index == 1 {
			outcome, answer = SendAccepted, nil
		}
		if _, err := f.store.Broadcast(context.Background(), prepared, 0,
			func(context.Context, []byte) (SendOutcome, string, error) { return outcome, prepared.TxID, answer }); err != nil {
			t.Fatalf("broadcast at %d sat/vB: %v", rate, err)
		}
		if index == 0 {
			first = prepared
		} else {
			second = prepared
		}
	}
	if got, want := f.reorgState(t), "broadcast tx="+second.TxID+" off_chain=false account=active"; got != want ||
		first.TxID == second.TxID {
		t.Fatalf("after two sends the payout is %q (versions %s, %s), want %q", got, first.TxID, second.TxID, want)
	}
	return first, second
}

// What the chain-neutral scanner writes for a detected transaction: a canonical block, the row and a live event.
func (f *outboundFixture) detectedIn(t *testing.T, position int, txHash string) uuid.UUID {
	t.Helper()
	blockID, blockHash := uuid.New(), fmt.Sprintf("%s%02x", strings.Repeat("d", 62), position)
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time,
			status, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical', now(), now())`,
		blockID, f.blockchainID, position, blockHash, strings.Repeat("78", 32))
	var policyID uuid.UUID
	if err := f.db.Raw(`SELECT policy_id FROM confirmation_policy_heads WHERE blockchain_id = ?`,
		f.blockchainID).Row().Scan(&policyID); err != nil {
		t.Fatal(err)
	}
	transactionID := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, inclusion_block_id, inclusion_position,
			inclusion_block_hash, state, effective_policy_id, effective_policy_version,
			required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
			required_position, confirmation_calculated_at, scanner_stale, metadata, created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, 'detected', ?, 1, 1, 0, 1, 0, ?, now(), FALSE, '{}'::jsonb, now(), now())`,
		transactionID, f.blockchainID, txHash, blockID, position, blockHash, policyID, position)
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, chain_transaction_id, block_id, block_position, block_hash,
			event_key, tx_id, event_kind, source, status, finality, allowlist_revision, event_time, metadata,
			created_at, updated_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, 'bitcoin_transfer', 'node', 'canonical', 'provisional', 1, now(),
			'{}'::jsonb, now(), now())`,
		uuid.New(), f.blockchainID, transactionID, blockID, position, blockHash, txHash, txHash)
	testutil.RecordPayoutTransfer(t, f.db, transactionID)
	return transactionID
}

// What scan.Scanner.rewind does to an affected transaction, in one transaction; its error halts the chain.
func (f *outboundFixture) rewind(t *testing.T, transactionID uuid.UUID) error {
	t.Helper()
	processor, err := confirmationworker.NewProcessor(f.db, "bitcoin-reorg-scanner")
	if err != nil {
		t.Fatal(err)
	}
	var rewound error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		rewound = runtime.Transaction(func(tx *gorm.DB) error {
			now, err := dbclock.Wall(tx)
			if err != nil {
				return err
			}
			if err := tx.Exec(`
				UPDATE chain_transactions
				   SET state = 'reverted', inclusion_block_id = NULL, inclusion_position = NULL,
				       inclusion_block_hash = NULL, current_confirmation_count = 0,
				       remaining_confirmation_count = required_confirmation_count, progress_percent = 0,
				       required_position = NULL, processed_position = NULL, confirmation_calculated_at = ?,
				       scanner_stale = true, scanner_lag = NULL, reverted_at = ?, updated_at = ?
				 WHERE id = ?`, now, now, now, transactionID).Error; err != nil {
				return err
			}
			if err := processor.ReverseReorgTx(context.Background(), tx, transactionID, now); err != nil {
				return err
			}
			return tx.Exec(`UPDATE chain_events SET status = 'orphaned', finality = 'provisional', updated_at = ?
				 WHERE chain_transaction_id = ?`, now, transactionID).Error
		})
	})
	return rewound
}

func (f *outboundFixture) settleAsRuntime(t *testing.T) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		if err := store.SettleNext(context.Background(), "settler-1"); err != nil {
			t.Fatalf("settle: %v", err)
		}
	})
}

func (f *outboundFixture) reorgState(t *testing.T) string {
	t.Helper()
	return f.scalar(t, `
		SELECT w.status || ' tx=' || COALESCE(w.tx_hash, '-') ||
		       ' off_chain=' || `+outbound.OffChain("w")+` ||
		       ' account=' || (SELECT string_agg(status, ',') FROM ledger_accounts
		                        WHERE blockchain_id = w.blockchain_id)
		  FROM withdrawals AS w WHERE w.id = ?`, f.withdrawalID)
}
