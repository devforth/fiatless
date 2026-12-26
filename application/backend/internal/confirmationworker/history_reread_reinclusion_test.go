package confirmationworker

// History walks beside a reorg: a walk that reads a payment in the block that took it back agrees with the scanner.

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	historyevm "github.com/devforth/fiatless/application/backend/internal/historybackfill/evm"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The stranger pays customer A 1 ether and 5 tokens in block 100, at the fee that block charged.
func (f evmCustomers) rereadObservation(blockHash, fee string) chainevm.Observation {
	return chainevm.Observation{
		TxHash: fencedTxHash, BlockHash: blockHash, BlockNumber: 100,
		From: f.stranger, To: new(f.customerA), ValueAtomic: "1000000000000000000", FeeAtomic: fee,
		Input: "0x", Succeeded: true,
		Logs: []chainevm.LogObservation{erc20TransferLog(3, f.contract, f.stranger, f.customerA, 5_000_000)},
	}
}

// A page of customer A's walk, as the history adapter builds it, committed by the production page writer.
func (f evmCustomers) historyWalk(t *testing.T, generation int64, observation chainevm.Observation) error {
	t.Helper()
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: f.native, Decimals: 18},
		map[string]chainevm.Asset{f.contract: {ChainAssetID: f.token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatal(err)
	}
	eventTime := time.Now().UTC().Truncate(time.Second)
	transaction, err := scan.CanonicalTransaction(decoded, nil, &eventTime)
	if err != nil {
		t.Fatal(err)
	}
	boundary, err := json.Marshal(map[string]any{
		"position": 101, "block_hash": "0x" + strings.Repeat("dd", 32), "checkpoint_id": uuid.New(),
		"checkpoint_version": 1, "checkpoint_stream": chainevm.Stream,
	})
	if err != nil {
		t.Fatal(err)
	}
	job := historybackfill.Job{
		ID: uuid.New(), DepositWalletID: f.depositA, WalletID: uuid.New(), BlockchainID: f.blockchainID,
		Address: f.customerA, Provider: historyevm.ProviderNode, Stream: historyevm.StreamHistory, Generation: generation,
		FrozenUpperBoundary: historybackfill.Boundary(boundary), OpaqueCursor: json.RawMessage(`{}`),
		AllowlistRevision: 1,
	}
	page := historybackfill.Page{OpaqueCursor: json.RawMessage(`{"relinked":true}`),
		Payload: historybackfill.NewBatch(job, []canonical.Transaction{transaction}),
		Read:    []canonical.BlockReference{transaction.Block}}
	var pageErr error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		writer, err := canonical.NewWriter(runtime, f.addressMode())
		if err != nil {
			t.Fatal(err)
		}
		pages, err := historybackfill.NewCanonicalPageWriter(writer)
		if err != nil {
			t.Fatal(err)
		}
		pageErr = runtime.Transaction(func(tx *gorm.DB) error {
			return pages.WriteHistoryPage(t.Context(), tx, job, page)
		})
	})
	return pageErr
}

func (f evmCustomers) assetRoots(t *testing.T, transactionID, asset uuid.UUID) (roots int64, net string) {
	t.Helper()
	if err := f.db.Raw(`
		SELECT count(*) FILTER (WHERE posting.reverses_posting_id IS NULL),
		       trim_scale(COALESCE(sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END), 0))::text
		  FROM ledger_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ? AND effect.chain_asset_id = ? AND effect.kind <> 'fee'`,
		transactionID, asset).Row().Scan(&roots, &net); err != nil {
		t.Fatal(err)
	}
	return roots, net
}

// A re-walk reads the transaction where the node re-included it, at a new fee: it is observed there, the walk
// commits, and each credit stays posted once.
func TestAHistoryReReadOfATransactionReincludedAtAnotherFeeCommits(t *testing.T) {
	t.Parallel()
	const firstFee, secondFee = "21000000000000", "42000000000000"
	f := seedEVMCustomersOn(t, "97")
	oldID := f.liveBlock(t, fencedOld, "canonical")
	f.liveCheckpoint(t, oldID, fencedOld)
	if err := f.historyWalk(t, 1, f.rereadObservation(fencedOld, firstFee)); err != nil {
		t.Fatalf("the first walk at block %s: %v", fencedOld[:10], err)
	}
	var transactionID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, fencedTxHash).Row().Scan(&transactionID); err != nil {
		t.Fatal(err)
	}
	confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID,
		canonical.BlockReference{ID: &oldID, Position: 100, Hash: fencedOld})

	// The node re-includes it in the winning fork's block 100, which charged another fee.
	f.rewindBlock100(t, oldID, fencedOld)
	newID := f.liveBlock(t, fencedNew, "canonical")
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: f.native, Decimals: 18},
		map[string]chainevm.Asset{f.contract: {ChainAssetID: f.token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	reincluded := f.rereadObservation(fencedNew, secondFee)
	decoded, err := decoder.Decode(reincluded)
	if err != nil {
		t.Fatal(err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	live, err := scan.CanonicalTransaction(decoded, &newID, &eventTime)
	if err != nil {
		t.Fatal(err)
	}
	if again := writeAsScanner(t, f.db, f.blockchainID, live, f.addressMode()); again != transactionID {
		t.Fatalf("the re-inclusion wrote another transaction row %s, want %s", again, transactionID)
	}
	confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID,
		canonical.BlockReference{ID: &newID, Position: 100, Hash: fencedNew})

	if err := f.historyWalk(t, 2, reincluded); err != nil {
		t.Fatalf("the re-walk at the re-inclusion's block %s: %v", fencedNew[:10], err)
	}
	f.settle(t)

	for asset, want := range map[uuid.UUID]string{f.native: "1", f.token: "5"} {
		if roots, net := f.assetRoots(t, transactionID, asset); roots != 1 || net != want {
			t.Errorf("asset %s has %d posting root(s) netting %s, want 1 and %s", asset, roots, net, want)
		}
	}
}

// After a reorg the scanner reads the payment's new block without its token transfer, orphaned with the old one: a walk
// that finds it there has it credited once, and it still knows what the old block said.
func TestAHistoryWalkRevivesATransferTheNewBlocksReadLacked(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomersOn(t, "97")
	oldID := f.liveBlock(t, fencedOld, "canonical")
	f.liveCheckpoint(t, oldID, fencedOld)
	full := f.rereadObservation(fencedOld, rereadFee)
	f.scanned(t, oldID, full)
	f.rewindBlock100(t, oldID, fencedOld)
	newID := f.liveBlock(t, fencedNew, "canonical")
	full.BlockHash = fencedNew
	partial := full
	partial.Logs = nil
	f.scanned(t, newID, partial)
	const orphan = `SELECT id FROM chain_events WHERE status = 'orphaned'`
	var before, after uuid.UUID
	if err := f.db.Raw(orphan).Row().Scan(&before); err != nil {
		t.Fatal(err)
	}
	// A walk that read the payment in a block no scanner holds revives nothing.
	elsewhere := full
	elsewhere.BlockNumber, elsewhere.BlockHash = 90, "0x"+strings.Repeat("ee", 32)
	if err := f.historyWalk(t, 9, elsewhere); err != nil {
		t.Fatal(err)
	}
	if err := f.db.Raw(orphan).Row().Scan(&after); err != nil || after != before {
		t.Fatalf("a walk over another block left the orphan %s, %v, want %s", after, err, before)
	}
	for generation := range int64(2) {
		if err := f.historyWalk(t, generation+1, full); err != nil {
			t.Fatalf("walk %d over the new block: %v", generation+1, err)
		}
		f.settle(t)
	}
	for asset, want := range map[uuid.UUID]string{f.token: "5", f.native: "1"} {
		if got := f.ledger(t, asset); got != want {
			t.Errorf("asset %s is credited %s, want %s once", asset, got, want)
		}
	}
	if err := f.db.Raw(`SELECT id FROM chain_events WHERE id = ? AND status = 'canonical' AND block_id = ?`, before, newID).
		Row().Scan(&after); err != nil {
		t.Fatalf("the orphaned event is not the live one at the new block: %v", err)
	}
}

// As above, but the new block moved another amount under the orphan's key: the walk replaces the orphan, as the scanner
// does.
func TestAHistoryWalkReplacesATransferTheNewBlockChanged(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomersOn(t, "97")
	oldID := f.liveBlock(t, fencedOld, "canonical")
	f.scanned(t, oldID, f.rereadObservation(fencedOld, rereadFee))
	f.rewindBlock100(t, oldID, fencedOld)
	newID := f.liveBlock(t, fencedNew, "canonical")
	changed := f.rereadObservation(fencedNew, rereadFee)
	changed.Logs = nil
	f.scanned(t, newID, changed)
	changed.Logs = []chainevm.LogObservation{erc20TransferLog(3, f.contract, f.stranger, f.customerA, 7_000_000)}
	for generation := range int64(2) {
		if err := f.historyWalk(t, generation+1, changed); err != nil {
			t.Fatalf("walk %d: %v", generation+1, err)
		}
		f.settle(t)
	}
	if token, native := f.ledger(t, f.token), f.ledger(t, f.native); token != "7" || native != "1" {
		t.Errorf("the ledger holds %s tokens and %s ether, want 7 and 1", token, native)
	}
}

// A transfer only a walk ever saw is orphaned and its block returns: the next walk revives it, and one that reads
// another amount in that same block conflicts.
func TestAHistoryWalkIsHeldToTheAnswerItGaveForABlockThatReturned(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomersOn(t, "97")
	blockID := f.liveBlock(t, fencedOld, "canonical")
	f.liveCheckpoint(t, blockID, fencedOld)
	full := f.rereadObservation(fencedOld, rereadFee)
	partial := full
	partial.Logs = nil
	f.scanned(t, blockID, partial)
	if err := f.historyWalk(t, 1, full); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	f.rewindBlock100(t, blockID, fencedOld)
	mustExec(t, f.db, `UPDATE chain_blocks SET status = 'canonical' WHERE id = ?`, blockID)
	f.scanned(t, blockID, partial)

	other := full
	other.Logs = []chainevm.LogObservation{erc20TransferLog(3, f.contract, f.stranger, f.customerA, 7_000_000)}
	if err := f.historyWalk(t, 2, other); !errors.Is(err, canonical.ErrContentConflict) {
		t.Fatalf("another amount in the same block: %v, want a conflict", err)
	}
	if err := f.historyWalk(t, 3, full); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	if got := f.ledger(t, f.token); got != "5" {
		t.Fatalf("the token is credited %s, want 5 once", got)
	}
}

// A stranger pays customer A tokens and no ether, in block 100.
func (f evmCustomers) tokenPayment(blockHash, fee string, atomic int64) chainevm.Observation {
	return chainevm.Observation{
		TxHash: fencedTxHash, BlockHash: blockHash, BlockNumber: 100,
		From: f.stranger, To: new(f.contract), ValueAtomic: "0", FeeAtomic: fee, Input: "0x", Succeeded: true,
		Logs: []chainevm.LogObservation{erc20TransferLog(3, f.contract, f.stranger, f.customerA, atomic)},
	}
}

// What the re-inclusion of fencedTxHash left: its row, its ledger, and what the merchant heard, in order.
type reincluded struct {
	State, Hash, Fee, Net string
	Held                  bool
	Live                  int64
	Events                []string
}

func (f evmCustomers) reincluded(t *testing.T, held uuid.UUID) reincluded {
	t.Helper()
	var id uuid.UUID
	var got reincluded
	if err := f.db.Raw(`
		SELECT id, state, COALESCE(inclusion_block_hash, ''), fee::text, inclusion_block_id IS NOT DISTINCT FROM ?,
		       (SELECT count(*) FROM chain_events AS event WHERE event.chain_transaction_id = transaction.id
		           AND event.status = 'canonical' AND event.finality = 'confirmed'
		           AND event.block_hash = transaction.inclusion_block_hash)
		  FROM chain_transactions AS transaction WHERE blockchain_id = ? AND tx_hash = ?`,
		held, f.blockchainID, fencedTxHash).Row().
		Scan(&id, &got.State, &got.Hash, &got.Fee, &got.Held, &got.Live); err != nil {
		t.Fatal(err)
	}
	got.Net = f.ledger(t, f.token)
	for _, event := range transactionEvents(t, lateLinkFixture{db: f.db, transactionID: id}, "") {
		said := fmt.Sprintf("%s %d", event.Type, event.Generation)
		for _, credit := range event.Credits {
			said += " " + credit.Amount
		}
		got.Events = append(got.Events, said)
	}
	return got
}

// The scanner went on past the new block 100, to blocks 101 and 102, and retention took its row. Returns the tip.
func (f evmCustomers) pruneBlock100(t *testing.T, newID uuid.UUID) uuid.UUID {
	t.Helper()
	f.liveBlockAt(t, 101, fenced101, fencedNew, "canonical")
	tip := f.liveBlockAt(t, 102, fenced102, fenced101, "canonical")
	f.liveCheckpointAt(t, 102, tip, fenced102)
	mustExec(t, f.db, `DELETE FROM chain_blocks WHERE id = ?`, newID)
	return tip
}

const fenced101, fenced102 = "0x1010101010101010101010101010101010101010101010101010101010101010",
	"0x1020202020202020202020202020202020202020202020202020202020202020"

// A reorg took a token payment back and the scanner's read of the new block lacked it: a walk that reads it there has
// it credited once, as the scanner's own re-inclusion does, with the new block's fee and amount, also once retention
// took the block's row and beside a rewind of the blocks above it.
func TestAHistoryWalkReincludesAPaymentTheNewBlocksReadLacked(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		fee    string
		atomic int64
		want   reincluded
	}{
		"the same answer": {rereadFee, 5_000_000, reincluded{Fee: "0.000021", Net: "5"}},
		"another fee":     {"42000000000000", 5_000_000, reincluded{Fee: "0.000042", Net: "5"}},
		"another amount":  {rereadFee, 7_000_000, reincluded{Fee: "0.000021", Net: "7"}},
	} {
		tc.want.State, tc.want.Hash, tc.want.Held, tc.want.Live = "confirmed", fencedNew, true, 2
		tc.want.Events = []string{"transaction.confirmed 1 5", "transaction.reverted 2 5",
			"transaction.confirmed 3 " + tc.want.Net}
		for _, by := range []string{"scanner", "walk", "walk of a pruned block"} {
			t.Run(name+" by the "+by, func(t *testing.T) {
				t.Parallel()
				f := seedEVMCustomersOn(t, "97")
				oldID := f.liveBlock(t, fencedOld, "canonical")
				f.scanned(t, oldID, f.tokenPayment(fencedOld, rereadFee, 5_000_000))
				f.rewindBlock100(t, oldID, fencedOld)
				newID := f.liveBlock(t, fencedNew, "canonical")
				f.liveCheckpoint(t, newID, fencedNew)
				again := f.tokenPayment(fencedNew, tc.fee, tc.atomic)
				want := tc.want
				var tip uuid.UUID
				if by == "walk of a pruned block" {
					tip, want.Held = f.pruneBlock100(t, newID), false
				}
				if by == "scanner" {
					f.scanned(t, newID, again)
				} else {
					// An index still on the old block changes nothing: refused while the scanner holds the height.
					stale := f.historyWalk(t, 9, f.tokenPayment(fencedOld, rereadFee, 5_000_000))
					if tip == uuid.Nil {
						refusedAsNotCanonical(t, stale, fencedOld)
					} else if stale != nil {
						t.Fatalf("a walk of the orphaned block below the scanner's rows: %v", stale)
					}
					for generation := range int64(2) {
						if err := f.historyWalk(t, generation+1, again); err != nil {
							t.Fatalf("walk %d: %v", generation+1, err)
						}
						if tip != uuid.Nil && generation == 0 {
							f.rewindBlockAt(t, 102, tip, fenced102, fenced101)
						}
						f.settle(t)
					}
				}
				if got := f.reincluded(t, newID); !reflect.DeepEqual(got, want) {
					t.Errorf("got  %+v\nwant %+v", got, want)
				}
			})
		}
	}
}

// Two customers' walks meet one reverted payment to both at the same time: one re-includes it, the other agrees, and
// each customer is credited once, whether the scanner holds the block's row or retention took it.
func TestTwoWalksOfOneRevertedPaymentCreditItOnce(t *testing.T) {
	t.Parallel()
	t.Run("a held block", func(t *testing.T) { twoWalksCreditOnce(t, false) })
	t.Run("a pruned block", func(t *testing.T) { twoWalksCreditOnce(t, true) })
}

func twoWalksCreditOnce(t *testing.T, pruned bool) {
	t.Parallel()
	f := seedEVMCustomersOn(t, "97")
	payment := func(blockHash string) chainevm.Observation {
		paid := f.tokenPayment(blockHash, rereadFee, 5_000_000)
		paid.Logs = append(paid.Logs, erc20TransferLog(4, f.contract, f.stranger, f.customerB, 2_000_000))
		return paid
	}
	oldID := f.liveBlock(t, fencedOld, "canonical")
	f.scanned(t, oldID, payment(fencedOld))
	f.rewindBlock100(t, oldID, fencedOld)
	newID := f.liveBlock(t, fencedNew, "canonical")
	f.liveCheckpoint(t, newID, fencedNew)
	if pruned {
		f.pruneBlock100(t, newID)
	}

	var transactionID uuid.UUID
	holder := f.db.Begin()
	t.Cleanup(func() { holder.Rollback() })
	if err := holder.Raw(`SELECT id FROM chain_transactions WHERE tx_hash = ? FOR UPDATE`, fencedTxHash).Row().
		Scan(&transactionID); err != nil {
		t.Fatal(err)
	}
	walks := make(chan error, 2)
	for generation := range int64(2) {
		go func() { walks <- f.historyWalk(t, generation+1, payment(fencedNew)) }()
	}
	for waited := 0; ; waited++ {
		var blocked int64
		if err := f.db.Raw(`SELECT count(DISTINCT lock.pid) FROM pg_locks AS lock JOIN pg_stat_activity AS session
			ON session.pid = lock.pid WHERE NOT lock.granted AND session.datname = current_database()`).Row().
			Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked == 2 {
			break
		}
		if waited == 1000 {
			t.Fatalf("%d walks wait for the payment's row, want 2", blocked)
		}
		time.Sleep(10 * time.Millisecond)
	}
	if err := holder.Commit().Error; err != nil {
		t.Fatal(err)
	}
	for range 2 {
		if err := <-walks; err != nil {
			t.Errorf("a walk beside the other: %v", err)
		}
	}
	f.settle(t)
	if roots, net := f.assetRoots(t, transactionID, f.token); roots != 2 || net != "7" {
		t.Errorf("the token has %d posting roots netting %s, want one for each customer and 7", roots, net)
	}
	if got := f.reincluded(t, newID); got.State != "confirmed" || got.Held == pruned || got.Live != 3 || len(got.Events) != 3 {
		t.Errorf("the payment is %+v, want confirmed at the new block and announced again once", got)
	}
}

// A payment of 1 to customer A confirmed, its block replaced, and no read of the new block gave it: the balance check of
// a chain that holds holds opens that gap. payment is the call in a block of that hash.
func missedByTheScanner(t *testing.T, holds string) (
	f evmCustomers, incident uuid.UUID, payment func(blockHash string) chainevm.Observation,
) {
	t.Helper()
	f = seedEVMCustomersOn(t, "97")
	payment = func(blockHash string) chainevm.Observation {
		paid := f.rereadObservation(blockHash, rereadFee)
		paid.Logs = nil
		return paid
	}
	oldID := f.liveBlock(t, fencedOld, "canonical")
	f.scanned(t, oldID, payment(fencedOld))
	f.rewindBlock100(t, oldID, fencedOld)
	newID := f.liveBlock(t, fencedNew, "canonical")
	f.liveCheckpoint(t, newID, fencedNew)
	mustExec(t, f.db, `UPDATE deposit_wallets SET history_sync_status = 'completed', history_sync_completed_at = now()
		WHERE id = ?`, f.depositA)
	f.compareA(t, holds)
	incident, delta := f.openIncident(t, "deposit_gap")
	if delta != holds {
		t.Fatalf("the balance check opened a gap of %s, want %s", delta, holds)
	}
	return f, incident, payment
}

// The balance check finds the payment no read gave, and an operator credits it by hand; a walk that finds it later takes
// the hand credit back as it posts.
func TestAWalkThatFindsAPaymentAnOperatorCreditedCountsItOnce(t *testing.T) {
	t.Parallel()
	f, incident, payment := missedByTheScanner(t, "1")
	creditAgain(t, f, incident, "1", fencedTxHash)
	if got := f.etherAtA(t, incident); got != "1 credited" {
		t.Fatalf("after the operator's credit the ledger holds %s", got)
	}
	if err := f.historyWalk(t, 1, payment(fencedNew)); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	if got := f.etherAtA(t, incident); got != "1 superseded" {
		t.Fatalf("after the walk the ledger holds %s, want the payment alone", got)
	}
}

// The block a reorg took comes back, and the scanner's read of it lacks the payment: a walk that reads it there is held
// to what the block said before.
func TestAHistoryWalkReincludesInAReturnedBlockOnlyWhatItSaidBefore(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomersOn(t, "97")
	blockID := f.liveBlock(t, fencedOld, "canonical")
	f.scanned(t, blockID, f.tokenPayment(fencedOld, rereadFee, 5_000_000))
	f.rewindBlock100(t, blockID, fencedOld)
	mustExec(t, f.db, `UPDATE chain_blocks SET status = 'canonical' WHERE id = ?`, blockID)
	f.liveCheckpoint(t, blockID, fencedOld)
	for field, other := range map[string]chainevm.Observation{
		"transaction fee":                       f.tokenPayment(fencedOld, "42000000000000", 5_000_000),
		"effect from:" + f.stranger + " amount": f.tokenPayment(fencedOld, rereadFee, 7_000_000),
	} {
		var conflict *canonical.ContentConflictError
		if err := f.historyWalk(t, 1, other); !errors.As(err, &conflict) || conflict.Field != field {
			t.Fatalf("another answer of the same block: %v, want a conflict over the %s", err, field)
		}
	}
	if err := f.historyWalk(t, 2, f.tokenPayment(fencedOld, rereadFee, 5_000_000)); err != nil {
		t.Fatal(err)
	}
	f.settle(t)
	if got := f.reincluded(t, blockID); got.State != "confirmed" || got.Net != "5" || got.Live != 2 {
		t.Fatalf("the payment its block gave again is %+v, want confirmed and 5 once", got)
	}
}

const rereadFee = "21000000000000"

// scanned writes block 100 as the scanner and confirms the payment there.
func (f evmCustomers) scanned(t *testing.T, block uuid.UUID, observation chainevm.Observation) {
	t.Helper()
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: f.native, Decimals: 18},
		map[string]chainevm.Asset{f.contract: {ChainAssetID: f.token, Decimals: 6}})
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatal(err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	live, err := scan.CanonicalTransaction(decoded, &block, &eventTime)
	if err != nil {
		t.Fatal(err)
	}
	id := writeAsScanner(t, f.db, f.blockchainID, live, f.addressMode())
	confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, id,
		canonical.BlockReference{ID: &block, Position: 100, Hash: observation.BlockHash})
}
