package runtime_test

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	historyevm "github.com/devforth/fiatless/application/backend/internal/historybackfill/evm"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm/clause"
)

// Lives here, not in scan: scan cannot import the EVM history adapter without a cycle.

type unusedCanonicalSource struct{}

func (unusedCanonicalSource) TransactionByHash(context.Context, string) (evm.CanonicalTransactionEvidence, error) {
	return evm.CanonicalTransactionEvidence{}, errors.New("unexpected canonical node call")
}

type boundaryProbeAssetLoader struct{}

func (boundaryProbeAssetLoader) LoadHistoryAssets(context.Context, historybackfill.Job) (historyevm.AssetSnapshot, error) {
	return historyevm.AssetSnapshot{}, errors.New("boundary accepted before asset probe")
}

type boundarySource struct {
	heads  scan.Heads
	header scan.BlockHeader
}

func (s *boundarySource) Heads(context.Context) (scan.Heads, error) { return s.heads, nil }

func (s *boundarySource) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	if position != s.header.Position {
		return scan.BlockHeader{}, errors.New("unexpected header position")
	}
	return s.header, nil
}

func (s *boundarySource) Block(context.Context, uint64) (scan.BlockEnvelope[evm.Observation], error) {
	return scan.BlockEnvelope[evm.Observation]{}, errors.New("provisioning must not read block contents")
}

func TestProvisionedCheckpointBoundaryIsImmediatelyHistoryAdapterValid(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	now := time.Now().UTC()
	coinID, chainID, blockchainID, assetID := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	coin := models.Coin{
		ID: coinID, Code: "evm-boundary-" + coinID.String(),
		Name: "Ether", Symbol: "ETH",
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
		BlockchainID: blockchainID, Revision: 1, Manifest: manifest,
		ContentHash: "sha256:" + assetID.String(), CreatedBy: "evm-boundary-test",
		ActivatedAt: now, CreatedAt: now.Add(-time.Second),
	}
	decimals := 18
	asset := models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: blockchainID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
		RegisteredRevision: 1,
		State:              models.ChainAssetStateActive, VerifiedPosition: new(int64), Verification: datatypes.JSON("{}"),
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
	anchor := scan.Head{Position: 1, Hash: "0x" + anchorHash}
	source := &boundarySource{
		heads: scan.Heads{
			Observed: anchor, Safe: &anchor, Finalized: &anchor, ObservedAt: now,
		},
		header: scan.BlockHeader{
			Position: 1, Hash: anchor.Hash, ParentHash: "0x" + strings.Repeat("0", 64),
			BlockTime: now.Add(-time.Minute),
		},
	}
	scanner, err := scan.NewScanner[evm.Observation](db, scan.Envelopes[evm.Observation](source), decoder, writer, scan.Config{
		Stream:       evm.Stream,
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
		"blockchain_id = ? AND stream = ?", blockchainID, evm.Stream).Error; err != nil {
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
	adapter, err := historyevm.NewAdapter(
		blockchainID, db, newFakeNodeState(newFakeNode(1, 1)), unusedCanonicalSource{}, boundaryProbeAssetLoader{},
	)
	if err != nil {
		t.Fatal(err)
	}
	// Reaching the asset probe proves the boundary was accepted; a rejected one fails before it.
	_, err = adapter.FetchPage(context.Background(), historybackfill.Job{
		BlockchainID: blockchainID, Provider: historyevm.ProviderNode,
		Stream: historyevm.StreamHistory, FrozenUpperBoundary: boundary,
		OpaqueCursor: json.RawMessage(`{}`), AllowlistRevision: 1,
	})
	if err == nil || !strings.Contains(err.Error(), "boundary accepted before asset probe") {
		t.Fatalf("history adapter rejected freshly provisioned boundary before asset loading: %v", err)
	}
}
