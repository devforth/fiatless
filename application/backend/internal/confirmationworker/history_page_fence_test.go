package confirmationworker

// History race regressions: a history page commits only at a block
// the live scanner holds canonical, so no token credit, history-created transaction, block-keyed event or treasury
// inflow sits at coordinates no rewind reaches (historybackfill fenceOnTheLiveChain).

import (
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const fencedTxHash = "0x" + "e7e6e5e4e3e2e1e0" + "e7e6e5e4e3e2e1e0" + "e7e6e5e4e3e2e1e0" + "e7e6e5e4e3e2e1e0"

// Asymmetric hashes: a page read at one of them can never pass for another.
const (
	fencedOld = "0x" + "a0a1a2a3a4a5a6a7a8a9aaabacadaeafa0a1a2a3a4a5a6a7a8a9aaabacadaeaf"
	fencedMid = "0x" + "b0b1b2b3b4b5b6b7b8b9babbbcbdbebfb0b1b2b3b4b5b6b7b8b9babbbcbdbebf"
	fencedNew = "0x" + "c0c1c2c3c4c5c6c7c8c9cacbcccdcecfc0c1c2c3c4c5c6c7c8c9cacbcccdcecf"
)

// A stranger's transaction in block 100: with ether, 1 ether to customer A; and a Transfer of 5 tokens to A at
// logIndex, which the decoder sees only once the token is listed.
func (f evmCustomers) fencedTransaction(
	t *testing.T, blockID *uuid.UUID, blockHash string, ether bool, logIndex uint64, knowsToken bool,
) canonical.Transaction {
	t.Helper()
	tokens := map[string]chainevm.Asset{}
	if knowsToken {
		tokens[f.contract] = chainevm.Asset{ChainAssetID: f.token, Decimals: 6}
	}
	decoder, err := chainevm.NewDecoder(chainevm.Asset{ChainAssetID: f.native, Decimals: 18}, tokens)
	if err != nil {
		t.Fatal(err)
	}
	to, value := f.contract, "0"
	if ether {
		to, value = f.customerA, "1000000000000000000"
	}
	decoded, err := decoder.Decode(chainevm.Observation{
		TxHash: fencedTxHash, BlockHash: blockHash, BlockNumber: 100,
		From: f.stranger, To: new(to), ValueAtomic: value, FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
		Logs: []chainevm.LogObservation{erc20TransferLog(logIndex, f.contract, f.stranger, f.customerA, 5_000_000)},
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	eventTime := time.Now().UTC().Truncate(time.Microsecond)
	transaction, err := scan.CanonicalTransaction(decoded, blockID, &eventTime)
	if err != nil {
		t.Fatal(err)
	}
	return transaction
}

// Block 100 as the scanner commits it.
func (f evmCustomers) liveBlock(t *testing.T, hash, status string) uuid.UUID {
	t.Helper()
	return f.liveBlockAt(t, 100, hash, "0x"+strings.Repeat("cd", 32), status)
}

func (f evmCustomers) liveBlockAt(t *testing.T, position int64, hash, parent, status string) uuid.UUID {
	t.Helper()
	id := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO chain_blocks (id, blockchain_id, position, block_hash, parent_hash, block_time, status)
		VALUES (?, ?, ?, ?, ?, now(), ?)`,
		id, f.blockchainID, position, hash, parent, status)
	return id
}

// The live stream's checkpoint just past block 100: the one stream the fence, the rewind and the confirmations read.
func (f evmCustomers) liveCheckpoint(t *testing.T, blockID uuid.UUID, hash string) {
	t.Helper()
	f.liveCheckpointAt(t, 100, blockID, hash)
}

func (f evmCustomers) liveCheckpointAt(t *testing.T, position int64, blockID uuid.UUID, hash string) {
	t.Helper()
	mustExec(t, f.db, `
		INSERT INTO chain_sync_checkpoints (
			id, blockchain_id, stream, next_position, last_block_id, last_block_hash, allowlist_revision,
			version, observed_position, observed_hash, node_heads_observed_at, last_successful_scan_at,
			scanner_stale, scanner_lag
		) VALUES (?, ?, ?, ?, ?, ?, 1, 1, ?, ?, now(), now(), false, 0)
		ON CONFLICT (blockchain_id, stream) DO UPDATE
		   SET next_position = EXCLUDED.next_position, last_block_id = EXCLUDED.last_block_id,
		       last_block_hash = EXCLUDED.last_block_hash, observed_position = EXCLUDED.observed_position,
		       observed_hash = EXCLUDED.observed_hash, version = chain_sync_checkpoints.version + 1`,
		uuid.New(), f.blockchainID, chainevm.Stream, position+1, blockID, hash, position, hash)
}

// A token re-walk page through the production page writer, as the runtime role.
func (f evmCustomers) historyPage(t *testing.T, transaction canonical.Transaction) error {
	t.Helper()
	job := historybackfill.Job{
		ID: uuid.New(), DepositWalletID: f.depositA, BlockchainID: f.blockchainID, Address: f.customerA,
		Provider: "history:etherscan", Stream: "history:etherscan:token", Generation: 1, AllowlistRevision: 1,
		FrozenUpperBoundary: historybackfill.Boundary(`{"position": 101, "block_hash": "0x` + strings.Repeat("dd", 32) +
			`", "checkpoint_stream": "` + chainevm.Stream + `"}`),
	}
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
			return pages.WriteHistoryPage(t.Context(), tx, job, historybackfill.Page{Payload: canonical.Batch{
				BlockchainID: f.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceIndexer,
				Provider: "history:etherscan", Status: models.ChainEventStatusObserved,
				Finality:     models.ChainFinalityProvisional,
				Transactions: []canonical.Transaction{transaction},
			}})
		})
	})
	return pageErr
}

func refusedAsNotCanonical(t *testing.T, err error, hash string) {
	t.Helper()
	var refused *historybackfill.SafeError
	if !errors.As(err, &refused) || refused.Code != "history_block_not_canonical" || !refused.BackPressure {
		t.Fatalf("a page read at %s, a block the live scanner does not hold, was not refused as such: %v", hash[:10], err)
	}
}

// The live scanner rewinds block 100 through its own rewind, on the stream the fence reads.
func (f evmCustomers) rewindBlock100(t *testing.T, blockID uuid.UUID, hash string) {
	t.Helper()
	parent := "0x" + strings.Repeat("cd", 32)
	seedRewindAncestor(t, f.db, f.blockchainID, 99, parent)
	f.rewindBlockAt(t, 100, blockID, hash, parent)
}

func (f evmCustomers) rewindBlockAt(t *testing.T, position int64, blockID uuid.UUID, hash, parent string) {
	t.Helper()
	f.liveCheckpointAt(t, position, blockID, hash)
	processor, err := NewProcessor(f.db, "history-fence-rewind")
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(f.db, f.addressMode())
	if err != nil {
		t.Fatal(err)
	}
	source := rewindSource{forkedHash: "0x" + strings.Repeat("f0", 32), position: uint64(position), parentHash: parent,
		blockTime: time.Now().UTC()}
	scanner, err := scan.NewScanner(f.db, scan.Envelopes(source), rewindDecoder{}, writer, scan.Config{
		Stream: chainevm.Stream, BlockchainID: f.blockchainID, AllowlistRevision: 1,
		Owner: "history-fence-rewind", Provider: "rewind-test", LeaseDuration: time.Minute, MaxReorgDepth: 8,
		ReorgProjector: processor, AddressMode: canonical.AddressCaseInsensitive,
	})
	if err != nil {
		t.Fatal(err)
	}
	if result, err := scanner.RunOnce(t.Context()); err != nil || result.Outcome != scan.OutcomeRewound {
		t.Fatalf("the live scanner did not rewind block %d: %+v, %v", position, result, err)
	}
}

func (f evmCustomers) settle(t *testing.T) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		processor, err := NewProcessor(runtime, "history-fence-settle")
		if err != nil {
			t.Fatal(err)
		}
		for pass := range 5 {
			err := processor.ProcessNext(t.Context(), f.blockchainID, chainevm.Stream)
			if errors.Is(err, ErrNoTransaction) {
				return
			}
			if err != nil {
				t.Fatalf("confirmation pass %d: %v", pass, err)
			}
		}
		t.Fatal("the confirmation worker never ran out of work")
	})
}

func (f evmCustomers) tokenRoots(t *testing.T, transactionID uuid.UUID) (roots int64, net string) {
	t.Helper()
	if err := f.db.Raw(`
		SELECT count(*) FILTER (WHERE posting.reverses_posting_id IS NULL),
		       trim_scale(COALESCE(sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END), 0))::text
		  FROM ledger_postings AS posting
		  JOIN chain_effects AS effect ON effect.id = posting.chain_effect_id
		  JOIN chain_events AS event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ? AND effect.chain_asset_id = ? AND effect.kind <> 'fee'`,
		transactionID, f.token).Row().Scan(&roots, &net); err != nil {
		t.Fatal(err)
	}
	return roots, net
}

func fencedRestAmounts(record *repositories.ExternalTransactionRecord) map[string]string {
	amounts := map[string]string{}
	for _, amount := range record.Amounts {
		amounts[amount.ChainAssetID.String()] = amount.Amount.String()
	}
	return amounts
}

// A token re-walk page at a block the scanner no longer keeps used to leave its credit observed at those
// coordinates, shown by getTransaction and never posted or announced. Now the page waits for the canonical block.
func TestAStaleTokenPageIsRefusedAndTheCreditPostsFromTheCanonicalBlock(t *testing.T) {
	t.Parallel()
	const before, between, after = "before the rewind", "after the rewind", "after the new block"
	for _, tc := range []struct {
		name, pageHash, pageAt string
		nodeKnowsToken         bool
	}{
		{"one reorg during the page: fetched before, committed after the rewind", fencedOld, between, true},
		{"two reorgs: the page saw a block the scanner never kept", fencedMid, before, true},
		{"one reorg: a lagging provider reports the replaced block", fencedOld, after, false},
		{"one reorg: the node recorded the token itself first", fencedOld, after, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := seedEVMCustomersOn(t, "97")
			oldID := f.liveBlock(t, fencedOld, "canonical")
			transactionID := writeAsScanner(t, f.db, f.blockchainID,
				f.fencedTransaction(t, &oldID, fencedOld, true, 3, false), f.addressMode())
			f.liveCheckpoint(t, oldID, fencedOld)
			stale := func() {
				refusedAsNotCanonical(t, f.historyPage(t, f.fencedTransaction(t, nil, tc.pageHash, true, 3, true)),
					tc.pageHash)
			}
			if tc.pageAt == before {
				stale()
			}
			f.rewindBlock100(t, oldID, fencedOld)
			if tc.pageAt == between {
				stale()
			}
			newID := f.liveBlock(t, fencedNew, "canonical")
			if again := writeAsScanner(t, f.db, f.blockchainID,
				f.fencedTransaction(t, &newID, fencedNew, true, 3, tc.nodeKnowsToken), f.addressMode()); again != transactionID {
				t.Fatalf("the re-inclusion wrote another transaction row %s, want %s", again, transactionID)
			}
			if tc.pageAt == after {
				stale()
			}
			confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID,
				canonical.BlockReference{ID: &newID, Position: 100, Hash: fencedNew})
			// The provider caught up: the page at the canonical block commits, and the late credit posts.
			if err := f.historyPage(t, f.fencedTransaction(t, nil, fencedNew, true, 3, true)); err != nil {
				t.Fatalf("the page at the canonical block: %v", err)
			}
			f.settle(t)

			store, err := repositories.NewSQLExternalAPIStore(f.db, nil, nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			record, err := store.GetTransaction(t.Context(), transactionID)
			if err != nil {
				t.Fatalf("getTransaction: %v", err)
			}
			want := map[string]string{f.native.String(): "1", f.token.String(): "5"}
			if got := fencedRestAmounts(record); !reflect.DeepEqual(got, want) {
				t.Fatalf("getTransaction amounts %v, want %v", got, want)
			}
			confirmed := transactionEvents(t, lateLinkFixture{db: f.db, transactionID: transactionID}, "transaction.confirmed")
			newest := confirmed[len(confirmed)-1]
			if credits := restWallets(record); len(credits) == 0 || !reflect.DeepEqual(newest.Credits, credits) {
				t.Errorf("the newest transaction.confirmed credits %v, getTransaction %v", newest.Credits, credits)
			}
			if roots, net := f.tokenRoots(t, transactionID); roots != 1 || net != "5" {
				t.Errorf("the 5-token credit has %d posting root(s) and nets %s, want 1 and 5", roots, net)
			}
		})
	}
}

// A token-only transfer the scanner never stored, which a lagging provider reports in the block the scanner
// orphaned, used to be confirmed by position, credited and announced there. Now only the canonical block is taken.
func TestAHistoryCreatedTransactionInAnOrphanedBlockIsRefused(t *testing.T) {
	t.Parallel()
	f := seedEVMCustomersOn(t, "97")
	f.liveBlock(t, fencedOld, "orphaned")
	newID := f.liveBlock(t, fencedNew, "canonical")
	f.liveCheckpoint(t, newID, fencedNew)

	refusedAsNotCanonical(t, f.historyPage(t, f.fencedTransaction(t, nil, fencedOld, false, 3, true)), fencedOld)
	var stored int64
	if err := f.db.Raw(`SELECT count(*) FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, fencedTxHash).Row().Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("the refused page left %d transaction row(s) (%v)", stored, err)
	}

	if err := f.historyPage(t, f.fencedTransaction(t, nil, fencedNew, false, 3, true)); err != nil {
		t.Fatalf("the page at the canonical block: %v", err)
	}
	var transactionID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, fencedTxHash).Row().Scan(&transactionID); err != nil {
		t.Fatal(err)
	}
	confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID,
		canonical.BlockReference{ID: &newID, Position: 100, Hash: fencedNew})
	if roots, net := f.tokenRoots(t, transactionID); roots != 1 || net != "5" {
		t.Errorf("the transfer in canonical block 100 has %d root(s) netting %s, want 1 and 5", roots, net)
	}
}

// A treasury re-walk page that read an outside inflow from a block the scanner does not hold used to
// create it there, and the open funding gate posted it: 12 TRX no canonical block carries. Now the page is refused.
func TestATreasuryPageFromABlockTheScannerDoesNotHoldPostsNothing(t *testing.T) {
	t.Parallel()
	f := seedTreasuryNetwork(t, tronTreasury)
	f.completeHistory(t, 1, f.assetID)
	f.drain(t)
	f.block(t, 50)
	amount, err := ledger.ParseExactAmount("12")
	if err != nil {
		t.Fatal(err)
	}
	const inflow = "e1e2e3e4e5e6e7e8e9eaebecedeeefe0e1e2e3e4e5e6e7e8e9eaebecedeeefe0"
	page := func(hash string) error {
		writer, err := canonical.NewWriter(f.db)
		if err != nil {
			t.Fatal(err)
		}
		pages, err := historybackfill.NewCanonicalPageWriter(writer)
		if err != nil {
			t.Fatal(err)
		}
		job := historybackfill.Job{ID: uuid.New(), WalletID: f.walletID, BlockchainID: f.blockchainID,
			AllowlistRevision: 1, Provider: "tronscan",
			FrozenUpperBoundary: historybackfill.Boundary(`{"position": 999, "checkpoint_stream": "` + f.stream + `"}`)}
		return f.db.Transaction(func(tx *gorm.DB) error {
			return pages.WriteHistoryPage(t.Context(), tx, job, historybackfill.Page{Payload: canonical.Batch{
				BlockchainID: f.blockchainID, AllowlistRevision: 1, Source: models.ChainEventSourceIndexer,
				Provider: "tronscan", Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
				Transactions: []canonical.Transaction{{
					TxHash: inflow, Block: canonical.BlockReference{Position: 50, Hash: hash},
					Events: []canonical.Event{{EventKey: "fixture:" + inflow, TxID: inflow, EventKind: "fixture_transfer",
						Effects: []canonical.Effect{{
							EffectKey: "to", ChainAssetID: f.assetID, Address: f.network.treasury,
							Amount: amount, RawAmount: "12000000", Kind: models.ChainEffectKindBalanceDelta}}}},
				}},
			}})
		})
	}

	refusedAsNotCanonical(t, page("f0f1f2f3f4f5f6f7f8f9fafbfcfdfefff0f1f2f3f4f5f6f7f8f9fafbfcfdfeff"), "fork-block-50")
	f.drain(t)
	if got := f.balance(t, f.assetID); !got.IsZero() {
		t.Fatalf("the treasury's ledger reads %s after a page from a fork block; want 0", got)
	}
	if err := page(f.blockHash(50)); err != nil {
		t.Fatalf("the page at the scanner's block 50: %v", err)
	}
	f.drain(t)
	if got := f.balance(t, f.assetID); got.String() != "12" {
		t.Fatalf("the treasury's ledger reads %s after the inflow at the scanner's block 50; want 12", got)
	}
}

// An ERC-20 key carries the block-wide log index. A transfer read from a short-lived fork (behind a filler,
// index 1) and again from the canonical block (index 0) used to be credited under both keys once the scanner
// re-included it: twice in the ledger, customer_payments and getTransaction. Now the fork read is refused.
func TestATransferReadAtTwoBlocksIsCreditedOnce(t *testing.T) {
	t.Parallel()
	const forkB = "0x" + "d0d1d2d3d4d5d6d7d8d9dadbdcdddedfd0d1d2d3d4d5d6d7d8d9dadbdcdddedf"
	f := seedEVMCustomersOn(t, "97")
	// The scanner committed block 100 before the address was tracked, so it stored no transfer row.
	aID := f.liveBlock(t, fencedOld, "canonical")
	f.liveCheckpoint(t, aID, fencedOld)

	refusedAsNotCanonical(t, f.historyPage(t, f.fencedTransaction(t, nil, forkB, false, 1, true)), forkB)
	if err := f.historyPage(t, f.fencedTransaction(t, nil, fencedOld, false, 0, true)); err != nil {
		t.Fatalf("the page at the canonical block: %v", err)
	}
	var transactionID uuid.UUID
	if err := f.db.Raw(`SELECT id FROM chain_transactions WHERE blockchain_id = ? AND tx_hash = ?`,
		f.blockchainID, fencedTxHash).Row().Scan(&transactionID); err != nil {
		t.Fatal(err)
	}
	confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID,
		canonical.BlockReference{ID: &aID, Position: 100, Hash: fencedOld})

	// The scanner rewinds block 100 and re-includes the transfer in the winning fork's block 100.
	f.rewindBlock100(t, aID, fencedOld)
	cID := f.liveBlock(t, fencedNew, "canonical")
	writeAsScanner(t, f.db, f.blockchainID, f.fencedTransaction(t, &cID, fencedNew, false, 0, true), f.addressMode())
	confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID,
		canonical.BlockReference{ID: &cID, Position: 100, Hash: fencedNew})

	if roots, net := f.tokenRoots(t, transactionID); roots != 1 || net != "5" {
		t.Errorf("one 5-token transfer has %d posting root(s) netting %s, want 1 and 5", roots, net)
	}
	var shown string
	if err := f.db.Raw(`SELECT trim_scale(COALESCE(sum(amount), 0))::text FROM customer_payments
		WHERE tx_hash = ? AND chain_asset_id = ?`, fencedTxHash, f.token).Row().Scan(&shown); err != nil {
		t.Fatal(err)
	}
	store, err := repositories.NewSQLExternalAPIStore(f.db, nil, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	record, err := store.GetTransaction(t.Context(), transactionID)
	if err != nil {
		t.Fatal(err)
	}
	if amounts := fencedRestAmounts(record); shown != "5" || amounts[f.token.String()] != "5" {
		t.Errorf("customer_payments shows %s and getTransaction %v for one 5-token transfer", shown, amounts)
	}
}
