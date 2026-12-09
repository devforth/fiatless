package runtime_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/canonical"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	tronaddress "github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/address"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type tronTestSource struct {
	heads   scan.Heads
	headers map[uint64]scan.BlockHeader
	blocks  map[uint64]scan.BlockEnvelope[tron.Observation]
}

func (s *tronTestSource) Heads(context.Context) (scan.Heads, error) { return s.heads, nil }

func (s *tronTestSource) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	header, ok := s.headers[position]
	if !ok {
		return scan.BlockHeader{}, fmt.Errorf("missing Tron header %d", position)
	}
	return header, nil
}

func (s *tronTestSource) Block(
	_ context.Context, position uint64,
) (scan.BlockEnvelope[tron.Observation], error) {
	block, ok := s.blocks[position]
	if !ok {
		return scan.BlockEnvelope[tron.Observation]{}, fmt.Errorf("missing Tron block %d", position)
	}
	return block, nil
}

func (s *tronTestSource) setHeads(position uint64, hash string) {
	head := scan.Head{Position: position, Hash: hash}
	s.heads = scan.Heads{
		Observed: head, Safe: &head, Finalized: &head, ObservedAt: time.Now().UTC(),
	}
}

func (s *tronTestSource) setBlock(block scan.BlockEnvelope[tron.Observation]) {
	s.blocks[block.Position] = block
	s.headers[block.Position] = block.Header()
}

// Bare lowercase hex, the spelling Tron itself uses and pkg/chainhash stores.
func tronTestHash(seed int) string { return fmt.Sprintf("%064x", seed) }

func tronTestAddress(seed byte) string {
	raw := make([]byte, 21)
	raw[0] = 0x41
	raw[20] = seed
	parsed, err := tronaddress.NewTronAddressFromBytes(raw)
	if err != nil {
		panic(err)
	}
	return parsed.String()
}

type tronScannerFixture struct {
	db           *gorm.DB
	scanner      *scan.Scanner[tron.Observation]
	source       *tronTestSource
	blockchainID uuid.UUID
	assetID      uuid.UUID
}

func newTronScannerFixture(t *testing.T) tronScannerFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	now := time.Now().UTC()
	coinID, chainID, blockchainID, assetID := uuid.New(), uuid.New(), uuid.New(), uuid.New()

	decimals := 6
	required := int64(1)
	policyID := uuid.New()
	rows := []any{
		&models.Coin{
			ID: coinID, Code: "tron-live-" + coinID.String(),
			Name: "Tronix", Symbol: "TRX",
		},
		&models.Chain{
			ID: chainID, Code: "tron-live-" + chainID.String(),
			Name: "Tron", Symbol: "TRX", NativeCoinID: &coinID, IsActive: true,
		},
		&models.Blockchain{
			ID: blockchainID, ChainID: chainID, Name: "Tron live test", Symbol: "TRX",
			Network: models.BlockchainNetwork(models.TronTestnetNile),
		},
		&models.AssetAllowlistRevision{
			BlockchainID: blockchainID, Revision: 1,
			Manifest: datatypes.JSON([]byte(
				`[{"asset_id":"` + assetID.String() + `","asset_key":"native","standard":"native",` +
					`"amount_model":"atomic_integer","decimals":6,"identity":{"kind":"native"}}]`)),
			ContentHash: "sha256:" + assetID.String(), CreatedBy: "tron-live-test",
			ActivatedAt: now, CreatedAt: now.Add(-time.Second),
		},
		&models.CanonicalAsset{
			ID: assetID, CoinID: coinID, BlockchainID: blockchainID, AssetKey: "native",
			Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
			Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)),
			RegisteredRevision: 1,
			State:              models.ChainAssetStateActive, VerifiedPosition: new(int64), Verification: datatypes.JSON("{}"),
		},
		&models.ConfirmationPolicy{
			ID: policyID, BlockchainID: blockchainID, Version: 1,
			RequiredConfirmationCount: &required,
			CreatedBy:                 "tron-live-test", ChangeReason: "test policy",
			CreatedAt: now.Add(-time.Second), ActivatedAt: now,
		},
		&models.ConfirmationPolicyHead{
			BlockchainID: blockchainID, PolicyID: policyID, PolicyVersion: 1,
			CreatedAt: now.Add(-time.Second),
		},
	}
	for _, row := range rows {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed Tron scanner fixture %T: %v", row, err)
		}
	}

	decoder, err := tron.NewDecoder(tron.Asset{ChainAssetID: assetID, Decimals: 6}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// Tron addresses are case-sensitive base58check, unlike EVM hex.
	writer, err := canonical.NewWriter(
		db, canonical.WithAddressMode(blockchainID, canonical.AddressExact))
	if err != nil {
		t.Fatal(err)
	}

	anchorHash := tronTestHash(1)
	source := &tronTestSource{
		headers: make(map[uint64]scan.BlockHeader),
		blocks:  make(map[uint64]scan.BlockEnvelope[tron.Observation]),
	}
	source.setBlock(scan.BlockEnvelope[tron.Observation]{
		Position: 1, Hash: anchorHash, ParentHash: tronTestHash(0),
		BlockTime: now.Add(-time.Minute),
	})
	source.setHeads(1, anchorHash)

	scanner, err := scan.NewScanner[tron.Observation](db, scan.Envelopes[tron.Observation](source), decoder, writer, scan.Config{
		Stream:       tron.Stream,
		BlockchainID: blockchainID, AllowlistRevision: 1,
		Owner: "tron-scanner", Provider: "tron-grpc",
		LeaseDuration: time.Minute, MaxReorgDepth: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := scanner.Provision(context.Background()); err != nil {
		t.Fatalf("provision Tron checkpoint: %v", err)
	}
	return tronScannerFixture{
		db: db, scanner: scanner, source: source,
		blockchainID: blockchainID, assetID: assetID,
	}
}

func TestTronScannerIngestsCanonicalTransferOnSharedMachinery(t *testing.T) {
	fixture := newTronScannerFixture(t)
	sender, payee := tronTestAddress(0x11), tronTestAddress(0x22)
	// The scanner stores only tracked-address transactions.
	testutil.SeedCustodyRoot(t, fixture.db, uuid.New(), fixture.blockchainID, payee)
	txHash := tronTestHash(0x2024)
	blockHash := tronTestHash(2)

	fixture.source.setBlock(scan.BlockEnvelope[tron.Observation]{
		Position: 2, Hash: blockHash, ParentHash: tronTestHash(1),
		BlockTime: time.Now().UTC(),
		Observations: []tron.Observation{{
			TxHash: txHash, BlockHash: blockHash, BlockNumber: 2, TransactionIndex: 0,
			ContractType: tron.ContractTypeTransfer, From: sender, To: &payee,
			ValueSun: "2500000", FeeSun: "1100", Succeeded: true,
		}},
	})
	fixture.source.setHeads(2, blockHash)

	result, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("commit Tron block: %v", err)
	}
	if result.Outcome != scan.OutcomeBlock || result.NextPosition != 3 {
		t.Fatalf("Tron commit result = %#v", result)
	}

	var transaction models.ChainTransaction
	if err := fixture.db.First(&transaction,
		"blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, txHash).Error; err != nil {
		t.Fatalf("load canonical Tron transaction: %v", err)
	}
	if transaction.SenderAddress == nil || *transaction.SenderAddress != sender {
		t.Fatalf("canonical sender = %v, want %s", transaction.SenderAddress, sender)
	}
	if transaction.RawFee == nil || *transaction.RawFee != "1100" {
		t.Fatalf("canonical raw fee = %v", transaction.RawFee)
	}
	if transaction.Fee == nil || transaction.Fee.String() != "0.0011" {
		t.Fatalf("canonical display fee = %v", transaction.Fee)
	}

	type effectRow struct {
		Address   string `gorm:"column:address"`
		RawAmount string `gorm:"column:raw_amount"`
		Kind      string `gorm:"column:kind"`
	}
	var effects []effectRow
	if err := fixture.db.Raw(`
		SELECT effect.address, effect.raw_amount, effect.kind
		  FROM chain_effects effect
		  JOIN chain_events event ON event.id = effect.event_id
		 WHERE event.chain_transaction_id = ?
		 ORDER BY effect.kind, effect.raw_amount
	`, transaction.ID).Scan(&effects).Error; err != nil {
		t.Fatal(err)
	}
	if len(effects) != 3 {
		t.Fatalf("canonical effects = %#v, want debit, credit and fee", effects)
	}

	var principalDebit, principalCredit, feeDebit int
	for _, effect := range effects {
		switch {
		case effect.Kind == string(models.ChainEffectKindFee):
			if effect.Address != sender || effect.RawAmount != "-1100" {
				t.Fatalf("fee effect = %#v", effect)
			}
			feeDebit++
		case effect.RawAmount == "-2500000" && effect.Address == sender:
			principalDebit++
		case effect.RawAmount == "2500000" && effect.Address == payee:
			principalCredit++
		default:
			t.Fatalf("unexpected canonical effect %#v", effect)
		}
	}
	if principalDebit != 1 || principalCredit != 1 || feeDebit != 1 {
		t.Fatalf("effect shape = %d/%d/%d", principalDebit, principalCredit, feeDebit)
	}
}

func TestTronScannerRewindsItsOwnFork(t *testing.T) {
	fixture := newTronScannerFixture(t)
	orphanedHash, canonicalHash := tronTestHash(20), tronTestHash(21)

	fixture.source.setBlock(scan.BlockEnvelope[tron.Observation]{
		Position: 2, Hash: orphanedHash, ParentHash: tronTestHash(1),
		BlockTime: time.Now().UTC(),
	})
	fixture.source.setHeads(2, orphanedHash)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatalf("commit pre-fork Tron block: %v", err)
	}

	fixture.source.setBlock(scan.BlockEnvelope[tron.Observation]{
		Position: 2, Hash: canonicalHash, ParentHash: tronTestHash(1),
		BlockTime: time.Now().UTC(),
	})
	fixture.source.setBlock(scan.BlockEnvelope[tron.Observation]{
		Position: 3, Hash: tronTestHash(30), ParentHash: canonicalHash,
		BlockTime: time.Now().UTC(),
	})
	fixture.source.setHeads(3, tronTestHash(30))

	rewind, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("rewind Tron fork: %v", err)
	}
	if rewind.Outcome != scan.OutcomeRewound || rewind.ReorgDepth != 1 || rewind.NextPosition != 2 {
		t.Fatalf("Tron rewind result = %#v", rewind)
	}

	var orphaned models.ChainBlock
	if err := fixture.db.First(&orphaned,
		"blockchain_id = ? AND position = 2 AND block_hash = ?",
		fixture.blockchainID, orphanedHash).Error; err != nil {
		t.Fatal(err)
	}
	if orphaned.Status != models.ChainBlockStatusOrphaned {
		t.Fatalf("orphaned block status = %s", orphaned.Status)
	}
}

func TestTronScannerUsesItsOwnStream(t *testing.T) {
	fixture := newTronScannerFixture(t)
	var checkpoint models.ChainSyncCheckpoint
	if err := fixture.db.First(&checkpoint,
		"blockchain_id = ?", fixture.blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.Stream != tron.Stream || checkpoint.Stream == "live:evm:canonical:v1" {
		t.Fatalf("Tron checkpoint stream = %q", checkpoint.Stream)
	}
}
