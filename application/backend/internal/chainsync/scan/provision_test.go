package scan

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type provisionFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	source       *fakeSource
	scanner      *Scanner[testObservation]
}

func newProvisionFixture(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	position uint64,
	hashSeed int,
	withRevision bool,
) provisionFixture {
	t.Helper()
	now := time.Now().UTC()
	coinID, chainID, assetID := uuid.New(), uuid.New(), uuid.New()
	coin := models.Coin{
		ID: coinID, Code: "provision-" + coinID.String(), Name: "Provision coin",
		Symbol: "PRV", IsActive: true,
	}
	if err := db.Omit(clause.Associations).Create(&coin).Error; err != nil {
		t.Fatalf("seed provision coin: %v", err)
	}
	chain := models.Chain{
		ID: chainID, Code: "provision-" + chainID.String(), Name: "Provision EVM",
		Symbol: "PRV", NativeCoinID: &coinID, IsActive: true,
	}
	if err := db.Omit(clause.Associations).Create(&chain).Error; err != nil {
		t.Fatalf("seed provision chain: %v", err)
	}
	blockchain := models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "Provision network", Symbol: "PRV",
		Network: models.BlockchainNetwork(models.EthereumTestnetSepolia),
	}
	if err := db.Omit(clause.Associations).Create(&blockchain).Error; err != nil {
		t.Fatalf("seed provision network: %v", err)
	}
	if withRevision {
		manifest := datatypes.JSON([]byte(fmt.Sprintf(
			`[{"asset_id":%q,"asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`,
			assetID.String(),
		)))
		revision := models.AssetAllowlistRevision{
			BlockchainID: blockchainID, Revision: 1, Manifest: manifest, AssetCount: 1,
			ContentHash: "sha256:" + assetID.String(), CreatedBy: "provision-test",
			ActivatedAt: now, CreatedAt: now.Add(-time.Second),
		}
		if err := db.Omit(clause.Associations).Create(&revision).Error; err != nil {
			t.Fatalf("seed provision revision: %v", err)
		}
	}

	decoder, err := newNativeTestDecoder(assetID)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(blockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	hash := testHash(hashSeed)
	block := emptyBlock(position, hash, testHash(hashSeed-1))
	finalized := Head{Position: position, Hash: hash}
	source := &fakeSource{
		heads: Heads{
			Observed: finalized, Safe: &finalized, Finalized: &finalized, ObservedAt: now,
		},
		blocks: map[uint64]BlockEnvelope[testObservation]{position: block}, blockErrors: make(map[uint64]error),
		headerCalls: make(map[uint64]int), blockCalls: make(map[uint64]int),
	}
	scanner, err := NewScanner(db, source, decoder, writer, Config{
		Stream: testStream, BlockchainID: blockchainID, AllowlistRevision: 1,
		Owner: "provision-test", Provider: "provision-rpc",
		LeaseDuration: time.Minute, MaxReorgDepth: 8,
	})
	if err != nil {
		t.Fatal(err)
	}
	return provisionFixture{db: db, blockchainID: blockchainID, source: source, scanner: scanner}
}

func TestProvisionAllPersistsEveryScannerAtomicallyAndIdempotently(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	first := newProvisionFixture(t, db,
		uuid.MustParse("00000000-0000-0000-0000-000000000011"), 3, 901, true)
	second := newProvisionFixture(t, db,
		uuid.MustParse("00000000-0000-0000-0000-000000000012"), 7, 902, true)

	// Reversed input: result order must not follow the database lock order.
	results, err := ProvisionAll(context.Background(), second.scanner, first.scanner)
	if err != nil {
		t.Fatalf("provision two scanners: %v", err)
	}
	assertProvisionResult(t, results[0], 7)
	assertProvisionResult(t, results[1], 3)

	var checkpoints []models.ChainSyncCheckpoint
	if err := db.Where("blockchain_id IN ?", []uuid.UUID{first.blockchainID, second.blockchainID}).
		Order("blockchain_id").Find(&checkpoints).Error; err != nil {
		t.Fatal(err)
	}
	if len(checkpoints) != 2 {
		t.Fatalf("checkpoint count = %d, want 2", len(checkpoints))
	}
	checkpointIDs := []uuid.UUID{checkpoints[0].ID, checkpoints[1].ID}

	replayed, err := ProvisionAll(context.Background(), first.scanner, second.scanner)
	if err != nil {
		t.Fatalf("replay provision two scanners: %v", err)
	}
	assertProvisionResult(t, replayed[0], 3)
	assertProvisionResult(t, replayed[1], 7)
	checkpoints = nil
	if err := db.Where("blockchain_id IN ?", []uuid.UUID{first.blockchainID, second.blockchainID}).
		Order("blockchain_id").Find(&checkpoints).Error; err != nil {
		t.Fatal(err)
	}
	if len(checkpoints) != 2 || checkpoints[0].ID != checkpointIDs[0] || checkpoints[1].ID != checkpointIDs[1] {
		t.Fatalf("idempotent checkpoint identities = %#v", checkpoints)
	}
	var blocks int64
	if err := db.Model(&models.ChainBlock{}).
		Where("blockchain_id IN ?", []uuid.UUID{first.blockchainID, second.blockchainID}).Count(&blocks).Error; err != nil {
		t.Fatal(err)
	}
	if blocks != 2 {
		t.Fatalf("bootstrap block count after replay = %d, want 2", blocks)
	}
}

func TestProvisionAllSecondNetworkPersistenceFailureRollsBackFirst(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	first := newProvisionFixture(t, db,
		uuid.MustParse("00000000-0000-0000-0000-000000000021"), 2, 911, true)
	second := newProvisionFixture(t, db,
		uuid.MustParse("00000000-0000-0000-0000-000000000022"), 4, 912, false)

	results, err := ProvisionAll(context.Background(), first.scanner, second.scanner)
	if !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("second-network persistence error = %v", err)
	}
	requirePinnedOn(t, err, second.blockchainID)
	if results != nil {
		t.Fatalf("failed atomic provision returned results: %#v", results)
	}
	first.source.mu.RLock()
	firstHeaderCalls := first.source.headerCalls[2]
	first.source.mu.RUnlock()
	second.source.mu.RLock()
	secondHeaderCalls := second.source.headerCalls[4]
	second.source.mu.RUnlock()
	if firstHeaderCalls != 1 || secondHeaderCalls != 1 {
		t.Fatalf("prepared header calls = %d/%d, want 1/1", firstHeaderCalls, secondHeaderCalls)
	}

	var checkpoints, blocks int64
	ids := []uuid.UUID{first.blockchainID, second.blockchainID}
	if err := db.Model(&models.ChainSyncCheckpoint{}).Where("blockchain_id IN ?", ids).Count(&checkpoints).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.ChainBlock{}).Where("blockchain_id IN ?", ids).Count(&blocks).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoints != 0 || blocks != 0 {
		t.Fatalf("rows after rolled-back provision checkpoints/blocks = %d/%d", checkpoints, blocks)
	}
}

// A caller provisioning several networks must learn which one its node failed on.
func TestProvisionAllPinsAnUnreadableAnchorOnItsNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	readable := newProvisionFixture(t, db,
		uuid.MustParse("00000000-0000-0000-0000-000000000026"), 2, 916, true)
	unreadable := newProvisionFixture(t, db,
		uuid.MustParse("00000000-0000-0000-0000-000000000027"), 3, 917, true)
	unreadable.source.mu.Lock()
	unreadable.source.blockErrors[3] = errors.New("provider no longer serves this block")
	unreadable.source.mu.Unlock()

	_, err := ProvisionAll(context.Background(), readable.scanner, unreadable.scanner)
	if err == nil || !strings.Contains(err.Error(), "provider no longer serves this block") {
		t.Fatalf("unreadable anchor provision error = %v", err)
	}
	requirePinnedOn(t, err, unreadable.blockchainID)
}

func requirePinnedOn(t *testing.T, err error, blockchainID uuid.UUID) {
	t.Helper()
	var pinned *NetworkError
	if !errors.As(err, &pinned) || pinned.BlockchainID != blockchainID {
		t.Fatalf("%v is not pinned on network %s", err, blockchainID)
	}
}

func TestProvisionAllPreflightSeesEveryExactBoundaryBeforeAnyWrite(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	first := newProvisionFixture(t, db,
		uuid.MustParse("00000000-0000-0000-0000-000000000023"), 3, 913, true)
	second := newProvisionFixture(t, db,
		uuid.MustParse("00000000-0000-0000-0000-000000000024"), 7, 914, true)
	gateErr := errors.New("historical provider is not indexed through boundary")
	var got []ProvisionBoundary
	results, err := ProvisionAllWithPreflight(
		context.Background(),
		func(_ context.Context, boundaries []ProvisionBoundary) error {
			got = append([]ProvisionBoundary(nil), boundaries...)
			boundaries[0].BlockchainID = uuid.Nil
			return gateErr
		},
		second.scanner, first.scanner,
	)
	if !errors.Is(err, gateErr) || results != nil {
		t.Fatalf("provision preflight result = %#v, %v", results, err)
	}
	if len(got) != 2 || got[0].BlockchainID != second.blockchainID || got[0].Position != 7 ||
		got[0].BlockHash != testHash(914) || got[1].BlockchainID != first.blockchainID ||
		got[1].Position != 3 || got[1].BlockHash != testHash(913) {
		t.Fatalf("provision preflight boundaries = %#v", got)
	}
	var checkpoints, blocks int64
	ids := []uuid.UUID{first.blockchainID, second.blockchainID}
	if err := db.Model(&models.ChainSyncCheckpoint{}).Where("blockchain_id IN ?", ids).Count(&checkpoints).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Model(&models.ChainBlock{}).Where("blockchain_id IN ?", ids).Count(&blocks).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoints != 0 || blocks != 0 {
		t.Fatalf("preflight failure wrote checkpoint/block rows %d/%d", checkpoints, blocks)
	}
}

func TestProvisionObservedOnlyHeadStartsBehindAcceptedReorgWindow(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := newProvisionFixture(t, db,
		uuid.MustParse("00000000-0000-0000-0000-000000000025"), 20, 915, true)
	anchorPosition := uint64(12)
	anchorHash := testHash(914)
	fixture.source.mu.Lock()
	fixture.source.heads.Safe = nil
	fixture.source.heads.Finalized = nil
	fixture.source.blocks[anchorPosition] = emptyBlock(anchorPosition, anchorHash, testHash(913))
	fixture.source.mu.Unlock()

	result, err := fixture.scanner.Provision(context.Background())
	if err != nil {
		t.Fatalf("provision observed-only scanner: %v", err)
	}
	assertProvisionResult(t, result, int64(anchorPosition))

	var checkpoint models.ChainSyncCheckpoint
	if err := db.First(&checkpoint, "blockchain_id = ? AND stream = ?", fixture.blockchainID, testStream).Error; err != nil {
		t.Fatal(err)
	}
	if checkpoint.ObservedPosition == nil || *checkpoint.ObservedPosition != 20 ||
		checkpoint.ScannerLag == nil || *checkpoint.ScannerLag != 8 ||
		checkpoint.LastBlockHash == nil || *checkpoint.LastBlockHash != anchorHash {
		t.Fatalf("observed-only checkpoint = %#v", checkpoint)
	}
	fixture.source.mu.RLock()
	anchorCalls := fixture.source.headerCalls[anchorPosition]
	headCalls := fixture.source.headerCalls[20]
	fixture.source.mu.RUnlock()
	if anchorCalls != 1 || headCalls != 0 {
		t.Fatalf("observed-only anchor/head header calls = %d/%d, want 1/0", anchorCalls, headCalls)
	}
}

func TestProvisionAllRejectsInvalidScannerSetsBeforeRPC(t *testing.T) {
	if _, err := ProvisionAll(context.Background()); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("empty scanner set error = %v", err)
	}
	if _, err := ProvisionAll(context.Background(), nil); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("nil scanner error = %v", err)
	}
	if _, err := ProvisionAll(nil, &Scanner[testObservation]{}); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("nil context error = %v", err)
	}

	db := testutil.NewPostgresDB(t)
	fixture := newProvisionFixture(t, db,
		uuid.MustParse("00000000-0000-0000-0000-000000000031"), 1, 921, true)
	if _, err := ProvisionAll(context.Background(), fixture.scanner, fixture.scanner); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("duplicate scanner error = %v", err)
	}
	fixture.source.mu.RLock()
	headerCalls := fixture.source.headerCalls[1]
	fixture.source.mu.RUnlock()
	if headerCalls != 0 {
		t.Fatalf("duplicate scanner performed %d RPC header calls", headerCalls)
	}

	otherDB := testutil.NewPostgresDB(t)
	other := newProvisionFixture(t, otherDB,
		uuid.MustParse("00000000-0000-0000-0000-000000000032"), 1, 922, true)
	if _, err := ProvisionAll(context.Background(), fixture.scanner, other.scanner); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("mixed database scanner error = %v", err)
	}
	fixture.source.mu.RLock()
	headerCalls = fixture.source.headerCalls[1]
	fixture.source.mu.RUnlock()
	other.source.mu.RLock()
	otherHeaderCalls := other.source.headerCalls[1]
	other.source.mu.RUnlock()
	if headerCalls != 0 || otherHeaderCalls != 0 {
		t.Fatalf("mixed database scanners performed RPC header calls %d/%d", headerCalls, otherHeaderCalls)
	}
}

func TestProvisionRejectsHaltedOrNoncanonicalExistingAnchor(t *testing.T) {
	t.Run("halted", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := newProvisionFixture(t, db,
			uuid.MustParse("00000000-0000-0000-0000-000000000041"), 5, 931, true)
		if _, err := fixture.scanner.Provision(context.Background()); err != nil {
			t.Fatal(err)
		}
		haltedAt := time.Now().UTC()
		if err := db.Model(&models.ChainSyncCheckpoint{}).
			Where("blockchain_id = ? AND stream = ?", fixture.blockchainID, testStream).
			Updates(map[string]any{"halted_at": haltedAt, "halt_reason": "operator_halt", "scanner_stale": true}).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.scanner.Provision(context.Background()); !errors.Is(err, ErrHalted) {
			t.Fatalf("halted checkpoint provision error = %v", err)
		}
	})

	t.Run("noncanonical anchor", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := newProvisionFixture(t, db,
			uuid.MustParse("00000000-0000-0000-0000-000000000042"), 6, 932, true)
		if _, err := fixture.scanner.Provision(context.Background()); err != nil {
			t.Fatal(err)
		}
		var checkpoint models.ChainSyncCheckpoint
		if err := db.First(&checkpoint, "blockchain_id = ? AND stream = ?", fixture.blockchainID, testStream).Error; err != nil {
			t.Fatal(err)
		}
		if err := db.Model(&models.ChainBlock{}).Where("id = ?", *checkpoint.LastBlockID).
			Update("status", models.ChainBlockStatusOrphaned).Error; err != nil {
			t.Fatal(err)
		}
		if _, err := fixture.scanner.Provision(context.Background()); !errors.Is(err, ErrInvalidConfiguration) {
			t.Fatalf("noncanonical anchor provision error = %v", err)
		}
	})

	t.Run("node fork ahead of checkpoint", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := newProvisionFixture(t, db,
			uuid.MustParse("00000000-0000-0000-0000-000000000043"), 6, 933, true)
		if _, err := fixture.scanner.Provision(context.Background()); err != nil {
			t.Fatal(err)
		}
		forkedAnchor := emptyBlock(6, testHash(934), testHash(932))
		fixture.source.mu.Lock()
		fixture.source.blocks[6] = forkedAnchor
		fixture.source.heads = Heads{
			Observed:   Head{Position: 8, Hash: testHash(936)},
			Safe:       &Head{Position: 7, Hash: testHash(935)},
			Finalized:  &Head{Position: 6, Hash: testHash(934)},
			ObservedAt: time.Now().UTC(),
		}
		fixture.source.mu.Unlock()

		if _, err := fixture.scanner.Provision(context.Background()); !errors.Is(err, ErrInvalidConfiguration) ||
			!strings.Contains(err.Error(), "node anchor hash differs") {
			t.Fatalf("forked existing anchor provision error = %v", err)
		}
	})
}

func assertProvisionResult(t *testing.T, result Result, boundary int64) {
	t.Helper()
	if result.Outcome != OutcomeProvisioned || result.Position == nil || *result.Position != boundary ||
		result.NextPosition != boundary+1 {
		t.Fatalf("provision result = %#v, want boundary %d", result, boundary)
	}
}
