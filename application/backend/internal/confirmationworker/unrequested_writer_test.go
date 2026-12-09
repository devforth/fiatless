package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/depositrecon"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The transaction from signed at position, decoded as the scanner would, its block stored but the transaction not.
func (f tronUnrequested) observe(
	t *testing.T, position int64, from string, observation chaintron.Observation,
) canonical.Transaction {
	t.Helper()
	blockHash, blockID := fmt.Sprintf("%064x", position+0x7e0), uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), 'canonical')`,
		blockID, f.blockchainID, position, blockHash, fmt.Sprintf("%064x", position-1+0x7e0))
	observation.TxHash, observation.BlockHash, observation.BlockNumber = fmt.Sprintf("%064x", position+0x7a),
		blockHash, uint64(position)
	observation.From, observation.Succeeded = from, true
	if observation.FeeSun == "" {
		observation.FeeSun = "0"
	}
	decoded, err := f.decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, &blockID, &eventTime, blockHash)
	if err != nil {
		t.Fatal(err)
	}
	return transaction
}

// The scanner's write of transaction inside tx.
func (f tronUnrequested) writeIn(tx *gorm.DB, transaction canonical.Transaction) error {
	writer, err := canonical.NewWriter(tx)
	if err != nil {
		return err
	}
	_, err = writer.WriteTx(context.Background(), tx, canonical.Batch{
		BlockchainID: f.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceNode,
		Provider: "writer-race:test", Status: models.ChainEventStatusCanonical,
		Finality: models.ChainFinalityProvisional, ObservedAt: time.Now().UTC().Truncate(time.Microsecond),
		ObservationMeta: []byte(`{"rpc":"writer-race"}`), Transactions: []canonical.Transaction{transaction},
	})
	return err
}

// What the incident query prints for customer's open incident: its id, amount and review.
func (f tronUnrequested) look(t *testing.T, customer string) (uuid.UUID, string, string) {
	t.Helper()
	var (
		incident       uuid.UUID
		amount, review string
	)
	if err := f.db.Raw(`
		SELECT id, trim_scale(amount)::text, unrequested_arrival_review(deposit_wallet_id, chain_asset_id)
		  FROM unrequested_arrival_incidents WHERE deposit_wallet_id = ? AND status = 'open'`,
		f.customers[customer]).Row().Scan(&incident, &amount, &review); err != nil {
		t.Fatalf("look at %s's open incident: %v", customer, err)
	}
	return incident, amount, review
}

// Someone else holding T1's key spends 4 of a stranger's 10 TRX with a 0.5 fee while the door accepts the 10: the
// spend's write is in flight when the door starts. The door waits for it and refuses, so the ledger never counts the
// 4.5 the address no longer holds.
func TestASpendTheScannerIsWritingWhenAnAcceptStartsIsCounted(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1 := f.addresses["t1"]
	f.confirm(t, 100, f.stranger, trxTransfer(t1, "10000000"))
	incident, amount, review := f.look(t, "t1")
	spend := trxTransfer(f.stranger, "4000000")
	spend.FeeSun = "500000"

	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	if err := f.writeIn(held, f.observe(t, 101, t1, spend)); err != nil {
		t.Fatalf("write the spend: %v", err)
	}
	door, decided := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		_, _, err := ops.ResolveArrival(context.Background(), door, ops.ResolveArrivalRequest{IncidentID: incident,
			Outcome: ops.ArrivalAccept, ExpectedAmount: amount, Review: review, Operator: "operator:alice",
			Reason: "TRX for USDT"})
		decided <- err
	}()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the spend: %v", err)
	}
	var err error
	select {
	case err = <-decided:
	case <-time.After(30 * time.Second):
		t.Fatal("the accept never returned")
	}
	requireArrivalRefusal(t, err, ops.ArrivalNotInCustody)
	if !strings.Contains(err.Error(), "with 4.5 TRX of it leaving in transactions still confirming") {
		t.Fatalf("the refusal %q does not name the spend", err)
	}
	f.requireNothingAccepted(t, "t1")
}

// A spend whose write reaches its insert while an accept holds the coin's naming lock (the scanner read no requested
// TRX before it): the insert waits for the accept, then names the customer's wallet, so the ledger debits it. A free
// transfer: its one effect at T1 is the trigger's to name, with no later effect the writer itself would name.
func TestAPaymentWrittenWhileAnAcceptRequestsTheAssetNamesTheWallet(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1 := f.addresses["t1"]
	transaction := f.observe(t, 101, t1, trxTransfer(f.stranger, "4000000"))

	// What an accept does first: the coin's naming lock, then its request, both uncommitted.
	held := runtimeConnection(t, f.db).Begin()
	t.Cleanup(func() { held.Rollback() })
	mustExec(t, held, `SELECT pg_advisory_xact_lock(unrequested_arrival_naming_key(?, ?))`, f.customers["t1"], f.native)
	mustExec(t, held, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id)
		VALUES (?, ?, ?)`, f.customers["t1"], f.blockchainID, f.native)

	writer, written := runtimeConnection(t, f.db), make(chan error, 1)
	go func() {
		written <- writer.Transaction(func(tx *gorm.DB) error { return f.writeIn(tx, transaction) })
	}()
	waitForBlockedSession(t, f.db)
	if err := held.Commit().Error; err != nil {
		t.Fatalf("commit the request: %v", err)
	}
	waitFor(t, "the write", written)
	if named := f.scalarText(t, `
		SELECT count(*)::text FROM chain_effects WHERE address = ? AND chain_asset_id = ? AND amount < 0
		   AND wallet_id = ?`, t1, f.native, f.wallets["t1"]); named != "1" {
		t.Fatalf("%s of the spend's effects at T1 name T1's wallet, want its one", named)
	}
	if visible := f.scalarText(t, `
		SELECT count(*)::text FROM ledger_chain_transaction_roles AS role
		  JOIN chain_transactions AS spend ON spend.id = role.chain_transaction_id
		 WHERE spend.tx_hash = ? AND role.role = 'deposit'`, transaction.TxHash); visible != "1" {
		t.Fatalf("the spend has %s deposit roles, want 1: unseen, its debit is never posted", visible)
	}
	f.drain(t, 101)
	if debited := f.scalarText(t, `
		SELECT trim_scale(COALESCE(sum(posting.amount), 0))::text FROM ledger_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		 WHERE effect.address = ? AND effect.chain_asset_id = ? AND posting.direction = 'debit'`, t1, f.native); debited != "4" {
		t.Fatalf("the ledger debits %s TRX at T1, want the 4 spent", debited)
	}
}

// A transaction of the address's earlier life as a history page carries it: indexer coordinates, no block id.
func (f tronUnrequested) historyTx(
	t *testing.T, position int64, from string, observation chaintron.Observation,
) canonical.Transaction {
	t.Helper()
	observation.TxHash, observation.BlockHash, observation.BlockNumber = fmt.Sprintf("%064x", position+0x7a),
		fmt.Sprintf("%064x", position+0x7e0), uint64(position)
	observation.From, observation.Succeeded = from, true
	if observation.FeeSun == "" {
		observation.FeeSun = "0"
	}
	decoded, err := f.decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, nil, &eventTime, "history:tronscan")
	if err != nil {
		t.Fatal(err)
	}
	return transaction
}

// One history page of customer's walk, written and committed by the production page writer as the runtime role.
func (f tronUnrequested) writePage(t *testing.T, customer string, page int, transaction canonical.Transaction) {
	t.Helper()
	job := historybackfill.Job{
		ID: uuid.New(), DepositWalletID: f.customers[customer], BlockchainID: f.blockchainID,
		Address: f.addresses[customer], Provider: "history:tronscan", Stream: "history:tronscan:native",
		Generation: 1, AllowlistRevision: 1,
		FrozenUpperBoundary: historybackfill.Boundary(`{"position": 200, "block_hash": "` + strings.Repeat("dd", 32) +
			`", "checkpoint_stream": "` + chaintron.Stream + `"}`),
	}
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error {
			writer, err := canonical.NewWriter(tx)
			if err != nil {
				return err
			}
			pages, err := historybackfill.NewCanonicalPageWriter(writer)
			if err != nil {
				return err
			}
			return pages.WriteHistoryPage(t.Context(), tx, job, historybackfill.Page{Payload: canonical.Batch{
				BlockchainID: f.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceIndexer,
				Provider: "history:tronscan", Status: models.ChainEventStatusObserved,
				Finality: models.ChainFinalityProvisional, ObservedAt: time.Now().UTC().Truncate(time.Microsecond),
				ObservationMeta: []byte(fmt.Sprintf(`{"page":%d}`, page)), Transactions: []canonical.Transaction{transaction},
			}})
		}); err != nil {
			t.Fatalf("write history page %d: %v", page, err)
		}
	})
}

// A history still being walked may hold a spend before the floor that nothing has read yet: an accept waits for the
// walk to complete, then nets the earlier life whole.
func TestAnAcceptWaitsForAHistoryStillRunning(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1 := f.addresses["t1"]
	f.setHistory(t, "t1", 200, "running")
	f.confirm(t, 210, f.stranger, trxTransfer(t1, "3000000"))
	_, _, err := f.resolve(t, "t1", ops.ArrivalAccept)
	requireArrivalRefusal(t, err, ops.ArrivalHistoryIncomplete)
	if !strings.Contains(err.Error(), "its history is running") {
		t.Fatalf("the refusal %q does not name the running walk", err)
	}
	f.requireNothingAccepted(t, "t1")

	// The walk reads newest first: the spend of 8 with a 0.5 fee at 120, the 10 received at 110; then it completes.
	spend := trxTransfer(f.stranger, "8000000")
	spend.FeeSun = "500000"
	f.writePage(t, "t1", 1, f.historyTx(t, 120, t1, spend))
	f.writePage(t, "t1", 2, f.historyTx(t, 110, f.stranger, trxTransfer(t1, "10000000")))
	f.setHistory(t, "t1", 200, "completed")
	f.drain(t, 210)
	resolved, decided, err := f.resolve(t, "t1", ops.ArrivalAccept)
	if err != nil || !decided || resolved.Amount != "4.5" {
		t.Fatalf("accept = %+v, decided %t, %v; want the 4.5 the address holds", resolved, decided, err)
	}
	f.drain(t, 210)
	if ledgerNet, held := f.trxAt(t, "t1"); ledgerNet != "4.5" || held != "4.5" {
		t.Fatalf("the ledger nets %s TRX at T1, which holds %s; want 4.5 both", ledgerNet, held)
	}
}

// The operator reviews one payment of 1; an equal one confirms after the look and a reorg then takes the first. A
// dismissal of the 1 reviewed is refused: the payment undecided now is not the one reviewed. Looking again, the
// operator sees the new one and decides it.
func TestADismissalOfTheReviewedAmountRefusesAPaymentNeverReviewed(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	seen := f.confirm(t, 100, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t2"], 1_000_000))
	incident, amount, review := f.look(t, "t2")
	f.confirm(t, 101, f.stranger, f.tokenTransfer(f.strangerTopic, f.topics["t2"], 1_000_000))
	revertThroughTheScanner(t, lateLinkFixture{db: f.db, transactionID: seen})
	mustExec(t, f.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE blockchain_id = ? AND position = 100`,
		f.blockchainID)

	dismiss := func(amount, review string) (ops.ResolvedArrival, bool, error) {
		var (
			resolved ops.ResolvedArrival
			decided  bool
			err      error
		)
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			resolved, decided, err = ops.ResolveArrival(t.Context(), runtime, ops.ResolveArrivalRequest{
				IncidentID: incident, Outcome: ops.ArrivalDismiss, ExpectedAmount: amount, Review: review,
				Operator: "operator:alice", Reason: "address-poisoning dust"})
		})
		return resolved, decided, err
	}
	_, decided, err := dismiss(amount, review)
	requireArrivalRefusal(t, err, ops.ArrivalChanged)
	if decided || !strings.Contains(err.Error(), "is not the payments you reviewed") {
		t.Fatalf("the refusal %q (decided %t) does not name the change of payments", err, decided)
	}
	if covered := f.scalarText(t, `SELECT count(*)::text FROM unrequested_arrival_dismissals`); covered != "0" {
		t.Fatalf("a refused dismissal covered %s payments", covered)
	}
	if got, want := f.incidents(t), []string{"customer-t2 token 1 open"}; !reflect.DeepEqual(got, want) {
		t.Fatalf("incidents = %q, want %q", got, want)
	}

	again, amountAgain, reviewAgain := f.look(t, "t2")
	if again != incident || amountAgain != amount || reviewAgain == review {
		t.Fatalf("the second look reads %s %s %s, want the same incident and amount under another review", again,
			amountAgain, reviewAgain)
	}
	if dismissed, decided, err := dismiss(amountAgain, reviewAgain); err != nil || !decided || dismissed.Amount != "1" {
		t.Fatalf("dismissing what is there now = %+v, decided %t, %v", dismissed, decided, err)
	}
}

// A spend the scanner wrote naming no wallet beside an accepted payment, as one written during an accept could before
// version 105: the ledger counts 10 at T1, which holds 5.5. The effects sum to what the node holds, yet the
// reconciliation raises the ledger above the chain by what the ledger itself counts.
func TestTheReconciliationRaisesWhatTheLedgerCountsAboveTheChain(t *testing.T) {
	t.Parallel()
	f := seedTronUnrequested(t)
	t1 := f.addresses["t1"]
	f.confirm(t, 100, f.stranger, trxTransfer(t1, "10000000"))
	spend := trxTransfer(f.stranger, "4000000")
	spend.FeeSun = "500000"
	f.confirm(t, 101, t1, spend)
	// What such an accept left: the coin requested and the 10 named, the spend not.
	mustExec(t, f.db, `
		INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id)
		VALUES (?, ?, ?)`, f.customers["t1"], f.blockchainID, f.native)
	mustExec(t, f.db, `UPDATE chain_effects SET wallet_id = ? WHERE address = ? AND chain_asset_id = ? AND amount > 0`,
		f.wallets["t1"], t1, f.native)
	mustExec(t, f.db, `
		INSERT INTO ledger_chain_transaction_roles (chain_transaction_id, blockchain_id, role)
		SELECT event.chain_transaction_id, event.blockchain_id, 'deposit'
		  FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE effect.address = ? AND effect.chain_asset_id = ? AND effect.amount > 0
		ON CONFLICT DO NOTHING`, t1, f.native)
	f.drain(t, 101)
	if ledgerNet, held := f.trxAt(t, "t1"); ledgerNet != "10" || held != "5.5" {
		t.Fatalf("premise: the ledger nets %s TRX at T1, which holds %s; want 10 and 5.5", ledgerNet, held)
	}

	read := func(_ context.Context, wallets []depositrecon.Wallet) ([]depositrecon.Reading, error) {
		var readings []depositrecon.Reading
		for _, wallet := range wallets {
			for _, asset := range wallet.Assets {
				answer := "0"
				if wallet.DepositWalletID == f.customers["t1"] && asset.ID == f.native {
					answer = "5.5"
				}
				balance, err := ledger.ParseExactAmount(answer)
				if err != nil {
					return nil, err
				}
				readings = append(readings, depositrecon.Reading{DepositWalletID: wallet.DepositWalletID,
					ChainAssetID: asset.ID, From: 101, To: 101, Balance: balance})
			}
		}
		return readings, nil
	}
	for _, age := range []string{"1 day", "2 minutes"} {
		mustExec(t, f.db, `UPDATE deposit_balance_readings SET read_at = read_at - ?::interval`, age)
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			if err := depositrecon.Run(t.Context(), runtime, f.blockchainID, read); err != nil &&
				!errors.Is(err, depositrecon.ErrNotRead) {
				t.Fatalf("reconcile: %v", err)
			}
		})
	}
	if got := f.scalarText(t, `
		SELECT COALESCE(string_agg(kind || ' ' || trim_scale(chain_balance)::text || ' ' ||
		                           trim_scale(ledger_balance)::text || ' ' || trim_scale(delta)::text, ', '), 'none')
		  FROM deposit_gap_incidents WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'open'`,
		f.customers["t1"], f.native); got != "ledger_above_chain 5.5 10 -4.5" {
		t.Fatalf("T1's open TRX incident is %q, want ledger_above_chain 5.5 10 -4.5", got)
	}
}
