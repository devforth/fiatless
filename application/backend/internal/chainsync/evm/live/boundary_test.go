package live_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/evm/live"
	"fiatless/internal/historybackfill"
	historyevm "fiatless/internal/historybackfill/evm"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	"fiatless/pkg/services/etherscan"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"
)

// This test lives in the EVM instantiation rather than with the chain-neutral
// machinery because it asserts an agreement between two EVM components: the
// boundary a freshly provisioned live checkpoint yields, and what the EVM
// history adapter will accept as a frozen upper boundary. The neutral scanner
// package cannot import the history adapter without an import cycle, and the
// assertion is EVM-specific anyway.

type unusedHistoryClient struct{}

func (unusedHistoryClient) ListNormalTransactions(context.Context, int64, string, int64, int64, int, int) ([]etherscan.Transaction, error) {
	return nil, errors.New("unexpected history client call")
}

func (unusedHistoryClient) ListInternalTransactions(context.Context, int64, string, int64, int64, int, int) ([]etherscan.Transaction, error) {
	return nil, errors.New("unexpected history client call")
}

func (unusedHistoryClient) ListERC20TransferLogs(context.Context, int64, string, string, bool, int64, int64, int, int) ([]etherscan.TransferLog, error) {
	return nil, errors.New("unexpected history client call")
}

// unusedCanonicalSource must never be reached: the boundary is validated, and
// then the asset snapshot is loaded, before any candidate is read from a node.
type unusedCanonicalSource struct{}

func (unusedCanonicalSource) TransactionByHash(context.Context, string) (evm.CanonicalTransactionEvidence, error) {
	return evm.CanonicalTransactionEvidence{}, errors.New("unexpected canonical node call")
}

type boundaryProbeAssetLoader struct{}

func (boundaryProbeAssetLoader) LoadHistoryAssets(context.Context, historybackfill.Job) (historyevm.AssetSnapshot, error) {
	return historyevm.AssetSnapshot{}, errors.New("boundary accepted before asset probe")
}

// boundarySource serves one anchor block, which is all provisioning reads.
type boundarySource struct {
	heads  evm.Heads
	header evm.BlockHeader
}

func (s *boundarySource) Heads(context.Context) (evm.Heads, error) { return s.heads, nil }

func (s *boundarySource) Header(_ context.Context, position uint64) (evm.BlockHeader, error) {
	if position != s.header.Position {
		return evm.BlockHeader{}, errors.New("unexpected header position")
	}
	return s.header, nil
}

func (s *boundarySource) Block(context.Context, uint64) (evm.BlockEnvelope, error) {
	return evm.BlockEnvelope{}, errors.New("provisioning must not read block contents")
}

func TestProvisionedCheckpointBoundaryIsImmediatelyHistoryAdapterValid(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	db := testutil.NewPostgresDB(t)
	now := time.Now().UTC()
	coinID, chainID, blockchainID, assetID := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	coin := models.Coin{
		ID: coinID, Code: "evm-boundary-" + coinID.String(),
		Name: "Ether", Symbol: "ETH", IsActive: true,
	}
	chain := models.Chain{
		ID: chainID, Code: "evm-boundary-" + chainID.String(),
		Name: "EVM", Symbol: "ETH", NativeCoinID: &coinID, IsActive: true,
	}
	blockchain := models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "EVM boundary test", Symbol: "ETH",
		Network: models.BlockchainNetwork(models.EthereumTestnetSepolia),
	}
	manifest := datatypes.JSON([]byte(
		`[{"asset_id":"` + assetID.String() + `","asset_key":"native","standard":"native",` +
			`"amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`))
	revision := models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 1, Manifest: manifest, AssetCount: 1,
		ContentHash: "sha256:" + assetID.String(), CreatedBy: "evm-boundary-test",
		ActivatedAt: now, CreatedAt: now.Add(-time.Second),
	}
	decimals := 18
	asset := models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: blockchainID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1,
	}
	for _, row := range []any{&coin, &chain, &blockchain, &revision, &asset} {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed boundary fixture %T: %v", row, err)
		}
	}

	decoder, decoderErr := evm.NewDecoder(evm.Asset{ChainAssetID: assetID, Decimals: 18}, nil)
	if err := decoderErr; err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(blockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	anchorHash := strings.Repeat("a", 64)
	anchor := evm.Head{Position: 1, Hash: "0x" + anchorHash}
	source := &boundarySource{
		heads: evm.Heads{
			Observed: anchor, Safe: &anchor, Finalized: &anchor, ObservedAt: now,
		},
		header: evm.BlockHeader{
			Position: 1, Hash: anchor.Hash, ParentHash: "0x" + strings.Repeat("0", 64),
			BlockTime: now.Add(-time.Minute),
		},
	}
	scanner, err := live.NewScanner(db, source, decoder, writer, live.Config{
		BlockchainID: blockchainID, AllowlistRevision: 1,
		Owner: "boundary-test", Provider: "boundary-rpc",
		LeaseDuration: time.Minute, MaxReorgDepth: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(context.Background()); err != nil {
		t.Fatalf("provision boundary checkpoint: %v", err)
	}

	var checkpoint models.ChainSyncCheckpoint
	if err := db.First(&checkpoint,
		"blockchain_id = ? AND stream = ?", blockchainID, live.Stream).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.Version != 1 || checkpoint.NextPosition != 2 || checkpoint.LastBlockHash == nil {
		t.Fatalf("new checkpoint cannot freeze history boundary: %#v", checkpoint)
	}

	boundary, err := json.Marshal(map[string]any{
		"position": checkpoint.NextPosition - 1, "block_hash": *checkpoint.LastBlockHash,
		"checkpoint_id": checkpoint.ID, "checkpoint_version": checkpoint.Version,
		"checkpoint_stream": checkpoint.Stream,
	})
	if err != nil {
		t.Fatal(err)
	}
	adapters, err := historyevm.NewAdapters(
		blockchainID, 1, unusedHistoryClient{}, unusedCanonicalSource{},
		boundaryProbeAssetLoader{}, historyevm.Config{},
	)
	if err != nil {
		t.Fatal(err)
	}
	// Reaching the asset probe proves the adapter accepted the boundary itself:
	// a rejected boundary fails before any asset loading happens.
	_, err = adapters[0].FetchPage(context.Background(), historybackfill.Job{
		BlockchainID: blockchainID, Provider: historyevm.ProviderEtherscanV2,
		Stream: historyevm.StreamTxList, FrozenUpperBoundary: boundary,
		OpaqueCursor: json.RawMessage(`{}`), AllowlistRevision: 1,
	})
	if err == nil || !strings.Contains(err.Error(), "boundary accepted before asset probe") {
		t.Fatalf("history adapter rejected freshly provisioned boundary before asset loading: %v", err)
	}
}
