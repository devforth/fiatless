package confirmationworker

// Round 18b HISTORYOBS: EVM history keyed an observation by its stream alone ("evm_txlist:<event key>"), so a re-walk
// that read a transaction the node had re-included in another block, at another fee, collided with the first walk's
// observation and failed with "event observation ... changed after content fencing" on every attempt.

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/historybackfill"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/testutil"
	"fiatless/pkg/services/etherscan"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// One transaction as the node answers for it now: indexer listing, node evidence and the walk's asset snapshot.
type rereadNode struct {
	f        evmCustomers
	evidence chainevm.CanonicalTransactionEvidence
}

func (n *rereadNode) ListNormalTransactions(
	context.Context, int64, string, int64, int64, int, int,
) ([]etherscan.Transaction, error) {
	return []etherscan.Transaction{{Hash: fencedTxHash}}, nil
}

func (n *rereadNode) ListERC20TransferLogs(
	context.Context, int64, string, string, bool, int64, int64, int, int,
) ([]etherscan.TransferLog, error) {
	return []etherscan.TransferLog{{TransactionHash: fencedTxHash}}, nil
}

func (n *rereadNode) TransactionByHash(context.Context, string) (chainevm.CanonicalTransactionEvidence, error) {
	return n.evidence, nil
}

func (n *rereadNode) LoadHistoryAssets(_ context.Context, job historybackfill.Job) (historyevm.AssetSnapshot, error) {
	snapshot := historyevm.AssetSnapshot{Revision: 1, Native: &chainevm.Asset{ChainAssetID: n.f.native, Decimals: 18}}
	if job.Stream == historyevm.StreamTokenTx {
		snapshot.Tokens = map[string]chainevm.Asset{n.f.contract: {ChainAssetID: n.f.token, Decimals: 6}}
	}
	return snapshot, nil
}

// The stranger pays customer A 1 ether and 5 tokens in block 100, at the fee that block charged.
func (f evmCustomers) rereadObservation(blockHash, fee string) chainevm.Observation {
	return chainevm.Observation{
		TxHash: fencedTxHash, BlockHash: blockHash, BlockNumber: 100,
		From: f.stranger, To: new(f.customerA), ValueAtomic: "1000000000000000000", FeeAtomic: fee,
		Input: "0x", Succeeded: true,
		Logs: []chainevm.LogObservation{erc20TransferLog(3, f.contract, f.stranger, f.customerA, 5_000_000)},
	}
}

// A page of customer A's walk on stream, read by the production adapter and committed by the production page writer.
func (f evmCustomers) historyWalk(t *testing.T, stream string, generation int64, observation chainevm.Observation) error {
	t.Helper()
	node := &rereadNode{f: f, evidence: chainevm.CanonicalTransactionEvidence{
		Observation: observation, BlockTime: time.Now().UTC().Truncate(time.Second)}}
	adapters, err := historyevm.NewAdapters(f.blockchainID, 97, node, node, node, historyevm.Config{PageSize: 1})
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
		Address: f.customerA, Provider: historyevm.ProviderEtherscanV2, Stream: stream, Generation: generation,
		FrozenUpperBoundary: historybackfill.Boundary(boundary), OpaqueCursor: json.RawMessage(`{}`),
		AllowlistRevision: 1,
	}
	for _, adapter := range adapters {
		if adapter.Key() != job.Key() {
			continue
		}
		page, err := adapter.FetchPage(t.Context(), job)
		if err != nil {
			t.Fatalf("read the %s page: %v", stream, err)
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
				return pages.WriteHistoryPage(t.Context(), tx, job, page)
			})
		})
		return pageErr
	}
	t.Fatalf("no EVM history adapter serves %s", stream)
	return nil
}

func (f evmCustomers) assetRoots(t *testing.T, transactionID, asset uuid.UUID) (roots int64, net string) {
	t.Helper()
	if err := f.db.Raw(`
		SELECT count(*) FILTER (WHERE posting.reverses_posting_id IS NULL),
		       trim_scale(COALESCE(sum(CASE posting.direction WHEN 'credit' THEN posting.amount ELSE -posting.amount END), 0))::text
		  FROM project_asset_postings AS posting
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
	for _, stream := range []string{historyevm.StreamTxList, historyevm.StreamTokenTx} {
		t.Run(stream, func(t *testing.T) {
			f := seedEVMCustomersOn(t, "97")
			oldID := f.liveBlock(t, fencedOld, "canonical")
			f.liveCheckpoint(t, oldID, fencedOld)
			if err := f.historyWalk(t, stream, 1, f.rereadObservation(fencedOld, firstFee)); err != nil {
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
			live, err := scan.CanonicalTransaction(decoded, &newID, &eventTime, "geth:block:"+fencedNew)
			if err != nil {
				t.Fatal(err)
			}
			if again := writeAsScanner(t, f.db, f.blockchainID, live, f.addressMode()); again != transactionID {
				t.Fatalf("the re-inclusion wrote another transaction row %s, want %s", again, transactionID)
			}
			confirmNamed(t, f.db, f.blockchainID, chainevm.Stream, transactionID,
				canonical.BlockReference{ID: &newID, Position: 100, Hash: fencedNew})

			if err := f.historyWalk(t, stream, 2, reincluded); err != nil {
				t.Fatalf("the re-walk at the re-inclusion's block %s: %v", fencedNew[:10], err)
			}
			f.settle(t)

			for asset, want := range map[uuid.UUID]string{f.native: "1", f.token: "5"} {
				if roots, net := f.assetRoots(t, transactionID, asset); roots != 1 || net != want {
					t.Errorf("asset %s has %d posting root(s) netting %s, want 1 and %s", asset, roots, net, want)
				}
			}
			var blocks []string
			if err := f.db.Raw(`
				SELECT observation.block_hash FROM chain_event_observations AS observation
				  JOIN chain_events AS event ON event.id = observation.chain_event_id
				 WHERE event.event_key = ? AND observation.source = 'indexer'
				 ORDER BY observation.first_observed_at, observation.id`,
				"evm:"+fencedTxHash+":native:root").Scan(&blocks).Error; err != nil {
				t.Fatal(err)
			}
			if want := []string{fencedOld, fencedNew}; fmt.Sprint(blocks) != fmt.Sprint(want) {
				t.Errorf("history observed the native transfer at %v, want once at each inclusion %v", blocks, want)
			}
		})
	}
}
