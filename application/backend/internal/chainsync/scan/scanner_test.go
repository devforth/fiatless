package scan

import (
	"context"
	"encoding/json"
	"errors"
	"fiatless/pkg/httpclient"
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

type fakeSource struct {
	mu          sync.RWMutex
	heads       Heads
	blocks      map[uint64]BlockEnvelope[testObservation]
	blockErrors map[uint64]error
	headerCalls map[uint64]int
	blockCalls  map[uint64]int
	// headsHook runs before every Heads answer; a test uses it to make the
	// head read outlive the step's context.
	headsHook func(context.Context) error
	// background records, per position, whether the request was marked as
	// background work.
	background map[uint64]bool
}

func (s *fakeSource) Heads(ctx context.Context) (Heads, error) {
	s.mu.RLock()
	hook, heads := s.headsHook, s.heads
	s.mu.RUnlock()
	if hook != nil {
		if err := hook(ctx); err != nil {
			return Heads{}, err
		}
	}
	return heads, nil
}

func (s *fakeSource) wasBackground(position uint64) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.background[position]
}

func (s *fakeSource) Header(_ context.Context, position uint64) (BlockHeader, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.headerCalls[position]++
	// Header and Block share one answer per position, as the real Solana
	// source's blockAt does: a skipped slot has no header either.
	if err := s.blockErrors[position]; err != nil {
		return BlockHeader{}, err
	}
	block, ok := s.blocks[position]
	if !ok {
		return BlockHeader{}, errors.New("missing block header")
	}
	return BlockHeader{
		Position: block.Position, Hash: block.Hash, ParentHash: block.ParentHash,
		BlockTime: block.BlockTime,
	}, nil
}

func (s *fakeSource) Block(ctx context.Context, position uint64) (BlockEnvelope[testObservation], error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blockCalls[position]++
	if s.background == nil {
		s.background = map[uint64]bool{}
	}
	s.background[position] = httpclient.IsBackground(ctx)
	if err := s.blockErrors[position]; err != nil {
		return BlockEnvelope[testObservation]{}, err
	}
	block, ok := s.blocks[position]
	if !ok {
		return BlockEnvelope[testObservation]{}, errors.New("missing block")
	}
	return block, nil
}

func (s *fakeSource) setHeads(position uint64, hash string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.heads = Heads{Observed: Head{Position: position, Hash: hash}, ObservedAt: time.Now().UTC()}
}

func (s *fakeSource) setBlock(block BlockEnvelope[testObservation]) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blocks[block.Position] = block
	delete(s.blockErrors, block.Position)
}

func (s *fakeSource) setBlockError(position uint64, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.blockErrors[position] = err
}

type scannerFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
	source       *fakeSource
	decoder      *nativeTestDecoder
	writer       *canonical.Writer
	config       Config
	scanner      *Scanner[testObservation]
}

func newScannerFixture(t *testing.T, maxReorgDepth uint64, projector ReorgProjector) scannerFixture {
	t.Helper()
	return newScannerFixtureWith(t, maxReorgDepth, projector, nil)
}

// newScannerFixtureWith lets a test put a wrapper between the scanner and the
// fake node, the way the runtime composes the prefetch.
func newScannerFixtureWith(
	t *testing.T, maxReorgDepth uint64, projector ReorgProjector,
	wrap func(Source[testObservation]) Source[testObservation],
) scannerFixture {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	now := time.Now().UTC()
	coinID, chainID, blockchainID, assetID := uuid.New(), uuid.New(), uuid.New(), uuid.New()
	coin := models.Coin{ID: coinID, Code: "evm-live-" + coinID.String(), Name: "Ether", Symbol: "ETH", IsActive: true}
	if err := db.Omit(clause.Associations).Create(&coin).Error; err != nil {
		t.Fatalf("seed live scanner coin: %v", err)
	}
	chain := models.Chain{ID: chainID, Code: "evm-live-" + chainID.String(), Name: "EVM", Symbol: "ETH", NativeCoinID: &coinID, IsActive: true}
	if err := db.Omit(clause.Associations).Create(&chain).Error; err != nil {
		t.Fatalf("seed live scanner chain: %v", err)
	}
	blockchain := models.Blockchain{ID: blockchainID, ChainID: chainID, Name: "EVM live test", Symbol: "ETH", Network: models.BlockchainNetwork(models.EthereumTestnetSepolia)}
	if err := db.Omit(clause.Associations).Create(&blockchain).Error; err != nil {
		t.Fatalf("seed live scanner network: %v", err)
	}
	manifest := datatypes.JSON([]byte(fmt.Sprintf(`[{"asset_id":%q,"asset_key":"native","standard":"native","amount_model":"atomic_integer","decimals":18,"identity":{"kind":"native"}}]`, assetID.String())))
	revision := models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 1, Manifest: manifest, AssetCount: 1,
		ContentHash: "sha256:" + assetID.String(), CreatedBy: "evm-live-test",
		ActivatedAt: now, CreatedAt: now.Add(-time.Second),
	}
	if err := db.Omit(clause.Associations).Create(&revision).Error; err != nil {
		t.Fatalf("seed live scanner revision: %v", err)
	}
	decimals := 18
	asset := models.CanonicalAsset{
		ID: assetID, CoinID: coinID, BlockchainID: blockchainID, AssetKey: "native",
		Standard: models.AssetStandardNative, AmountModel: ledger.AmountModelAtomicInteger,
		Decimals: &decimals, Identity: datatypes.JSON([]byte(`{"kind":"native"}`)), RegisteredRevision: 1,
	}
	if err := db.Omit(clause.Associations).Create(&asset).Error; err != nil {
		t.Fatalf("seed live scanner asset: %v", err)
	}
	required := int64(1)
	policyID := uuid.New()
	policy := models.ConfirmationPolicy{
		ID: policyID, BlockchainID: blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "evm-live-test", ChangeReason: "test policy",
		CreatedAt: now.Add(-time.Second), ActivatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatalf("seed live scanner policy: %v", err)
	}
	head := models.ConfirmationPolicyHead{
		BlockchainID: blockchainID, PolicyID: policyID, PolicyVersion: 1,
		ActivatedBy: "evm-live-test", ActivationReason: "test policy",
		CreatedAt: now.Add(-time.Second), UpdatedAt: now, ActivatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&head).Error; err != nil {
		t.Fatalf("seed live scanner policy head: %v", err)
	}
	// The scanner stores only transactions a tracked address takes part in;
	// transferBlock's sender is this deployment's signer, so its traffic is ours.
	binding := models.ChainSignerBinding{
		BlockchainID: blockchainID, SignerProfile: "evm-live-test", DerivationScheme: "bip44",
		CoinType: 60, MainAddress: testAddress(1), MainDerivationPath: "m/44'/60'/0'/0/0",
		ActivatedAt: now, CreatedBy: "evm-live-test", ChangeReason: "test signer",
		CreatedAt: now.Add(-time.Second),
	}
	if err := db.Omit(clause.Associations).Create(&binding).Error; err != nil {
		t.Fatalf("seed live scanner signer binding: %v", err)
	}

	decoder, err := newNativeTestDecoder(assetID)
	if err != nil {
		t.Fatal(err)
	}
	writer, err := canonical.NewWriter(db, canonical.WithAddressMode(blockchainID, canonical.AddressCaseInsensitive))
	if err != nil {
		t.Fatal(err)
	}
	hash1 := testHash(1)
	block1 := emptyBlock(1, hash1, testHash(0))
	finalized := Head{Position: 1, Hash: hash1}
	source := &fakeSource{
		heads: Heads{
			Observed: finalized, Safe: &finalized, Finalized: &finalized, ObservedAt: now,
		},
		blocks: map[uint64]BlockEnvelope[testObservation]{1: block1}, blockErrors: make(map[uint64]error),
		headerCalls: make(map[uint64]int), blockCalls: make(map[uint64]int),
	}
	config := Config{
		Stream: testStream, BlockchainID: blockchainID, AllowlistRevision: 1,
		Owner: "scanner-a", Provider: "test-rpc", LeaseDuration: time.Minute,
		MaxReorgDepth: maxReorgDepth, ReorgProjector: projector,
		AddressMode: canonical.AddressCaseInsensitive,
	}
	var scanned Source[testObservation] = source
	if wrap != nil {
		scanned = wrap(source)
	}
	scanner, err := NewScanner(db, scanned, decoder, writer, config)
	if err != nil {
		t.Fatal(err)
	}
	provisioned, err := scanner.Provision(context.Background())
	if err != nil {
		t.Fatalf("provision live scanner: %v", err)
	}
	if provisioned.Outcome != OutcomeProvisioned || provisioned.Position == nil || *provisioned.Position != 1 || provisioned.NextPosition != 2 {
		t.Fatalf("bootstrap result = %#v", provisioned)
	}
	return scannerFixture{
		db: db, blockchainID: blockchainID, assetID: assetID,
		source: source, decoder: decoder, writer: writer, config: config, scanner: scanner,
	}
}

func (f scannerFixture) checkpoint(t *testing.T) models.ChainSyncCheckpoint {
	t.Helper()
	var checkpoint models.ChainSyncCheckpoint
	if err := f.db.First(&checkpoint, "blockchain_id = ? AND stream = ?", f.blockchainID, testStream).Error; err != nil {
		t.Fatal(err)
	}
	return checkpoint
}

func (f scannerFixture) replacementScanner(t *testing.T, owner string, writer Writer) *Scanner[testObservation] {
	t.Helper()
	config := f.config
	config.Owner = owner
	scanner, err := NewScanner(f.db, f.source, f.decoder, writer, config)
	if err != nil {
		t.Fatal(err)
	}
	return scanner
}

func TestProvisionUsesReceiptFreeHeader(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	fixture.source.mu.RLock()
	headerCalls := fixture.source.headerCalls[1]
	blockCalls := fixture.source.blockCalls[1]
	fixture.source.mu.RUnlock()
	if headerCalls != 1 || blockCalls != 0 {
		t.Fatalf("bootstrap header/block calls = %d/%d, want 1/0", headerCalls, blockCalls)
	}
}

func TestRunOnceRejectsCanceledContextBeforeClaim(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := fixture.scanner.RunOnce(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled RunOnce error = %v", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.LeaseOwner != nil || checkpoint.LeaseAcquiredAt != nil || checkpoint.LeaseExpiresAt != nil {
		t.Fatalf("canceled RunOnce claimed a lease: %#v", checkpoint)
	}
}

func TestFailureCleanupSurvivesCanceledTaskContext(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	lease, err := fixture.scanner.claim(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	cause := errors.New("injected task failure")

	// A canceled context means the step was cut short, not that the node
	// refused: the lease still comes back (the cleanup runs on its own
	// context), and nothing is marked.
	err = fixture.scanner.fail(ctx, lease, "injected_failure", cause)
	if !errors.Is(err, cause) || !errors.Is(err, ErrStepInterrupted) {
		t.Fatalf("persist canceled-task failure: %v", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.LeaseOwner != nil || checkpoint.LastError != nil {
		t.Fatalf("failure cleanup checkpoint = %#v", checkpoint)
	}
}

func TestCleanupTimeoutMustFitInsideLease(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	config := fixture.config
	config.CleanupTimeout = config.LeaseDuration
	if _, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("cleanup timeout at lease duration error = %v", err)
	}
}

func TestReorgFenceWaitsPastCleanupAndExpiredLeaseUsingImmutableAnchor(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	config := fixture.config
	config.Owner = "short-reorg-fence-scanner"
	config.LeaseDuration = 60 * time.Millisecond
	config.CleanupTimeout = 10 * time.Millisecond
	scanner, err := NewScanner(fixture.db, fixture.source, fixture.decoder, fixture.writer, config)
	if err != nil {
		t.Fatal(err)
	}
	lease, err := scanner.claim(t.Context())
	if err != nil {
		t.Fatal(err)
	}

	lockReady := make(chan struct{})
	releaseLock := make(chan struct{})
	lockDone := make(chan error, 1)
	go func() {
		lockDone <- fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(
				"SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR SHARE", lease.ID,
			).Error; err != nil {
				return err
			}
			close(lockReady)
			<-releaseLock
			return nil
		})
	}()
	<-lockReady

	fenceDone := make(chan error, 1)
	go func() { fenceDone <- scanner.markReorgPending(t.Context(), lease) }()
	select {
	case err := <-fenceDone:
		close(releaseLock)
		t.Fatalf("reorg fence ended before pre-authorized lock release: %v", err)
	case <-time.After(120 * time.Millisecond):
	}
	close(releaseLock)
	if err := <-lockDone; err != nil {
		t.Fatalf("release pre-authorized checkpoint lock: %v", err)
	}
	if err := <-fenceDone; err != nil {
		t.Fatalf("reorg fence after expired scanner lease: %v", err)
	}
	checkpoint := fixture.checkpoint(t)
	if !checkpoint.ScannerStale || checkpoint.LastError == nil ||
		*checkpoint.LastError != "reorg_projection_pending" {
		t.Fatalf("durable post-wait reorg fence = %#v", checkpoint)
	}
}

func TestReorgAncestorWalkUsesReceiptFreeHeaders(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, old2, old3 := testHash(1), testHash(810), testHash(811)
	fixture.source.setBlock(emptyBlock(2, old2, hash1))
	fixture.source.setHeads(2, old2)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	fixture.source.setBlock(emptyBlock(3, old3, old2))
	fixture.source.setHeads(3, old3)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	fixture.source.mu.RLock()
	blockCallsBefore := fixture.source.blockCalls[2]
	headerCallsBefore := fixture.source.headerCalls[2]
	fixture.source.mu.RUnlock()
	new3, new4 := testHash(812), testHash(813)
	fixture.source.setBlock(emptyBlock(4, new4, new3))
	fixture.source.setHeads(4, new4)

	result, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("header-only reorg walk: %v", err)
	}
	if result.Outcome != OutcomeRewound || result.ReorgDepth != 1 || result.NextPosition != 3 {
		t.Fatalf("header-only reorg result = %#v", result)
	}
	fixture.source.mu.RLock()
	blockCallsAfter := fixture.source.blockCalls[2]
	headerCallsAfter := fixture.source.headerCalls[2]
	fixture.source.mu.RUnlock()
	if blockCallsAfter != blockCallsBefore || headerCallsAfter != headerCallsBefore+1 {
		t.Fatalf("ancestor block/header calls before=%d/%d after=%d/%d", blockCallsBefore, headerCallsBefore, blockCallsAfter, headerCallsAfter)
	}
}

func TestProvisionAndContiguousHPlusOneCommit(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, hash2 := testHash(1), testHash(2)
	fixture.source.setBlock(transferBlock(2, hash2, hash1, testHash(200)))
	fixture.source.setHeads(2, hash2)

	result, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("commit H+1: %v", err)
	}
	if result.Outcome != OutcomeBlock || result.Position == nil || *result.Position != 2 || result.NextPosition != 3 {
		t.Fatalf("H+1 result = %#v", result)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 3 || checkpoint.LastBlockHash == nil || *checkpoint.LastBlockHash != hash2 ||
		checkpoint.Version != 2 || checkpoint.ScannerStale || checkpoint.ScannerLag == nil || *checkpoint.ScannerLag != 0 {
		t.Fatalf("checkpoint after H+1 = %#v", checkpoint)
	}
	var blocks, events, transactions int64
	fixture.db.Model(&models.ChainBlock{}).Where("blockchain_id = ? AND status = 'canonical'", fixture.blockchainID).Count(&blocks)
	fixture.db.Model(&models.ChainEvent{}).Where("blockchain_id = ?", fixture.blockchainID).Count(&events)
	fixture.db.Model(&models.ChainTransaction{}).Where("blockchain_id = ?", fixture.blockchainID).Count(&transactions)
	if blocks != 2 || events != 2 || transactions != 1 {
		t.Fatalf("materialized blocks/events/transactions = %d/%d/%d", blocks, events, transactions)
	}
}

type abortingWriter struct {
	base Writer
}

func (w abortingWriter) WriteTx(ctx context.Context, tx *gorm.DB, batch canonical.Batch) (canonical.Result, error) {
	result, err := w.base.WriteTx(ctx, tx, batch)
	if err != nil {
		return canonical.Result{}, err
	}
	return result, errors.New("injected crash after canonical write")
}

func (w abortingWriter) PersistConflict(ctx context.Context, conflict *canonical.ContentConflictError) error {
	return w.base.PersistConflict(ctx, conflict)
}

func TestCrashAfterCanonicalWriteRollsBackBlockAndCursor(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setBlock(transferBlock(2, hash2, testHash(1), testHash(201)))
	fixture.source.setHeads(2, hash2)
	scanner := fixture.replacementScanner(t, "crashing-scanner", abortingWriter{base: fixture.writer})

	if _, err := scanner.RunOnce(context.Background()); err == nil || !strings.Contains(err.Error(), "injected crash") {
		t.Fatalf("crash result error = %v", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 2 || checkpoint.LastError == nil || *checkpoint.LastError != "commit_failed" {
		t.Fatalf("checkpoint advanced after crash: %#v", checkpoint)
	}
	var blocks, events int64
	fixture.db.Model(&models.ChainBlock{}).Where("blockchain_id = ? AND position = 2", fixture.blockchainID).Count(&blocks)
	fixture.db.Model(&models.ChainEvent{}).Where("blockchain_id = ?", fixture.blockchainID).Count(&events)
	if blocks != 0 || events != 0 {
		t.Fatalf("crashed transaction left blocks/events = %d/%d", blocks, events)
	}
}

func TestEmptyBlockCommitsContiguousBlockAndCursor(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(210)
	fixture.source.setBlock(emptyBlock(2, hash2, testHash(1)))
	fixture.source.setHeads(2, hash2)

	result, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("commit empty block: %v", err)
	}
	if result.Outcome != OutcomeBlock || result.Canonical != (canonical.Result{}) {
		t.Fatalf("empty block result = %#v", result)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 3 || checkpoint.Version != 2 || checkpoint.LastBlockHash == nil || *checkpoint.LastBlockHash != hash2 {
		t.Fatalf("empty block checkpoint = %#v", checkpoint)
	}
	var blocks, transactions, events int64
	fixture.db.Model(&models.ChainBlock{}).Where("blockchain_id = ? AND position = 2 AND status = 'canonical'", fixture.blockchainID).Count(&blocks)
	fixture.db.Model(&models.ChainTransaction{}).Where("blockchain_id = ?", fixture.blockchainID).Count(&transactions)
	fixture.db.Model(&models.ChainEvent{}).Where("blockchain_id = ?", fixture.blockchainID).Count(&events)
	if blocks != 1 || transactions != 0 || events != 0 {
		t.Fatalf("empty block rows blocks/transactions/events = %d/%d/%d", blocks, transactions, events)
	}
}

func TestTwoReplicasAndStaleLeaseAreFenced(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	first, err := fixture.scanner.claim(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	secondScanner := fixture.replacementScanner(t, "scanner-b", fixture.writer)
	if _, err := secondScanner.claim(context.Background()); !errors.Is(err, ErrLeaseUnavailable) {
		t.Fatalf("concurrent replica claim error = %v", err)
	}

	acquired, expires := time.Now().UTC().Add(-2*time.Minute), time.Now().UTC().Add(-time.Minute)
	if err := fixture.db.Model(&models.ChainSyncCheckpoint{}).Where("id = ?", first.ID).Updates(map[string]any{
		"lease_acquired_at": acquired, "lease_expires_at": expires,
	}).Error; err != nil {
		t.Fatalf("age first lease: %v", err)
	}
	second, err := secondScanner.claim(context.Background())
	if err != nil {
		t.Fatalf("reclaim stale lease: %v", err)
	}
	if second.LeaseOwner == nil || *second.LeaseOwner != "scanner-b" || second.LeaseAcquiredAt == nil || second.LeaseAcquiredAt.Equal(*first.LeaseAcquiredAt) {
		t.Fatalf("reclaimed lease = %#v", second)
	}
	if err := fixture.scanner.finishNoWork(context.Background(), first, Heads{Observed: Head{Position: 1, Hash: testHash(1)}}); !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("stale worker fence error = %v", err)
	}
}

func TestMissingReceiptNeverAdvances(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setHeads(2, hash2)
	fixture.source.setBlockError(2, errors.New("missing receipt"))

	if _, err := fixture.scanner.RunOnce(context.Background()); err == nil || !strings.Contains(err.Error(), "missing receipt") {
		t.Fatalf("missing receipt error = %v", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 2 || checkpoint.LastError == nil || *checkpoint.LastError != "read_block_failed" {
		t.Fatalf("checkpoint advanced after missing receipt: %#v", checkpoint)
	}
}

func TestShallowReorgOrphansNodeAndHistoryThenResurrects(t *testing.T) {
	runShallowReorg(t, newScannerFixture(t, 8, nil))
}

// TestShallowReorgThroughThePrefetchSource runs the same fork with blocks
// prefetched ahead of the scanner: a block fetched before the fork must not
// survive the rewind, and nothing past the observed head may be requested.
func TestShallowReorgThroughThePrefetchSource(t *testing.T) {
	runShallowReorg(t, newScannerFixtureWith(t, 8, nil,
		func(source Source[testObservation]) Source[testObservation] {
			return NewPrefetchSource[testObservation](source, 3)
		}))
}

func runShallowReorg(t *testing.T, fixture scannerFixture) {
	t.Helper()
	hash1, oldHash2, newHash2, hash3 := testHash(1), testHash(20), testHash(21), testHash(30)
	txHash := testHash(202)
	fixture.source.setBlock(transferBlock(2, oldHash2, hash1, txHash))
	fixture.source.setHeads(2, oldHash2)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	projectID, _, balanceStore := seedProjectionFailureBalance(t, fixture)
	position := int64(2)
	history := models.ChainEvent{
		ID: uuid.New(), BlockchainID: fixture.blockchainID, BlockPosition: &position, BlockHash: &oldHash2,
		EventKey: "history-only:" + txHash, TxID: testHash(999), EventKind: "history_only",
		Source: models.ChainEventSourceIndexer, Status: models.ChainEventStatusObserved,
		Finality: models.ChainFinalityProvisional, AllowlistRevision: 1, Metadata: datatypes.JSON([]byte(`{}`)),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&history).Error; err != nil {
		t.Fatalf("insert history overlap row: %v", err)
	}

	fixture.source.setBlock(emptyBlock(1, hash1, testHash(0)))
	fixture.source.setBlock(transferBlock(2, newHash2, hash1, txHash))
	fixture.source.setBlock(emptyBlock(3, hash3, newHash2))
	fixture.source.setHeads(3, hash3)
	rewind, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("rewind shallow fork: %v", err)
	}
	if rewind.Outcome != OutcomeRewound || rewind.ReorgDepth != 1 || rewind.NextPosition != 2 {
		t.Fatalf("shallow rewind result = %#v", rewind)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.ScannerStale || checkpoint.ScannerLag == nil || *checkpoint.ScannerLag != 2 {
		t.Fatalf("post-rewind catch-up checkpoint = %#v", checkpoint)
	}
	balances, balanceErr := balanceStore.GetProjectBalances(t.Context(), projectID, fixture.blockchainID)
	if balanceErr != nil || len(balances) != 1 || balances[0].Available.String() != "0" || balances[0].Spendable {
		t.Fatalf("post-rewind lagging balance = %#v err=%v", balances, balanceErr)
	}
	var oldBlock models.ChainBlock
	if err := fixture.db.First(&oldBlock, "blockchain_id = ? AND position = 2 AND block_hash = ?", fixture.blockchainID, oldHash2).Error; err != nil {
		t.Fatal(err)
	}
	if oldBlock.Status != models.ChainBlockStatusOrphaned {
		t.Fatalf("old block status = %s", oldBlock.Status)
	}
	var orphanCount int64
	fixture.db.Model(&models.ChainEvent{}).Where("blockchain_id = ? AND block_position = 2 AND block_hash = ? AND status = 'orphaned'", fixture.blockchainID, oldHash2).Count(&orphanCount)
	if orphanCount != 3 {
		t.Fatalf("orphaned old-fork node+history events = %d, want 3", orphanCount)
	}

	resurrected, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("parse replacement block: %v", err)
	}
	if resurrected.Outcome != OutcomeBlock || resurrected.Position == nil || *resurrected.Position != 2 {
		t.Fatalf("replacement result = %#v", resurrected)
	}
	checkpoint = fixture.checkpoint(t)
	if checkpoint.ScannerLag == nil || *checkpoint.ScannerLag != 1 {
		t.Fatalf("replacement catch-up checkpoint = %#v", checkpoint)
	}
	balances, balanceErr = balanceStore.GetProjectBalances(t.Context(), projectID, fixture.blockchainID)
	if balanceErr != nil || len(balances) != 1 || balances[0].Available.String() != "0" || balances[0].Spendable {
		t.Fatalf("partially caught-up balance = %#v err=%v", balances, balanceErr)
	}
	var transaction models.ChainTransaction
	if err := fixture.db.First(&transaction, "blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, txHash).Error; err != nil {
		t.Fatal(err)
	}
	if transaction.State != models.ChainTransactionStateDetected || transaction.InclusionBlockHash == nil || *transaction.InclusionBlockHash != newHash2 {
		t.Fatalf("resurrected transaction = %#v", transaction)
	}
	var canonicalEvents int64
	fixture.db.Model(&models.ChainEvent{}).Where("chain_transaction_id = ? AND status = 'canonical' AND block_hash = ?", transaction.ID, newHash2).Count(&canonicalEvents)
	if canonicalEvents != 2 {
		t.Fatalf("resurrected canonical events = %d", canonicalEvents)
	}
	catchup, err := fixture.scanner.RunOnce(context.Background())
	if err != nil || catchup.Outcome != OutcomeBlock || catchup.Position == nil || *catchup.Position != 3 {
		t.Fatalf("finish replacement catch-up: result=%#v err=%v", catchup, err)
	}
	checkpoint = fixture.checkpoint(t)
	if checkpoint.ScannerLag == nil || *checkpoint.ScannerLag != 0 {
		t.Fatalf("caught-up replacement checkpoint = %#v", checkpoint)
	}
	balances, balanceErr = balanceStore.GetProjectBalances(t.Context(), projectID, fixture.blockchainID)
	if balanceErr != nil || len(balances) != 1 || balances[0].Available.String() != "1" || !balances[0].Spendable {
		t.Fatalf("caught-up replacement balance = %#v err=%v", balances, balanceErr)
	}
}

func TestDeepReorgHaltsWithoutChangingCanonicalState(t *testing.T) {
	fixture := newScannerFixture(t, 1, nil)
	hash1, old2, old3 := testHash(1), testHash(40), testHash(41)
	fixture.source.setBlock(emptyBlock(2, old2, hash1))
	fixture.source.setHeads(2, old2)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	fixture.source.setBlock(emptyBlock(3, old3, old2))
	fixture.source.setHeads(3, old3)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	new2, new3, new4 := testHash(50), testHash(51), testHash(52)
	fixture.source.setBlock(emptyBlock(2, new2, hash1))
	fixture.source.setBlock(emptyBlock(4, new4, new3))
	fixture.source.setHeads(4, new4)
	if _, err := fixture.scanner.RunOnce(context.Background()); !errors.Is(err, ErrHalted) {
		t.Fatalf("deep reorg error = %v", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.HaltedAt == nil || checkpoint.HaltReason == nil || *checkpoint.HaltReason != "reorg_depth_exceeded" || checkpoint.NextPosition != 4 {
		t.Fatalf("deep reorg checkpoint = %#v", checkpoint)
	}
	var canonical int64
	fixture.db.Model(&models.ChainBlock{}).Where("blockchain_id = ? AND position IN (2,3) AND status = 'canonical'", fixture.blockchainID).Count(&canonical)
	if canonical != 2 {
		t.Fatalf("deep reorg changed %d canonical blocks", 2-canonical)
	}
}

func TestCanonicalChainGapHaltsWithoutAdvance(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	if err := fixture.db.Model(&models.ChainBlock{}).
		Where("blockchain_id = ? AND position = 1", fixture.blockchainID).
		Updates(map[string]any{"status": models.ChainBlockStatusOrphaned, "updated_at": time.Now().UTC()}).Error; err != nil {
		t.Fatalf("create canonical gap: %v", err)
	}
	hash2 := testHash(220)
	fixture.source.setBlock(emptyBlock(2, hash2, testHash(219)))
	fixture.source.setHeads(2, hash2)

	if _, err := fixture.scanner.RunOnce(context.Background()); !errors.Is(err, ErrHalted) {
		t.Fatalf("canonical gap error = %v", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 2 || checkpoint.HaltReason == nil || *checkpoint.HaltReason != "canonical_chain_gap" {
		t.Fatalf("canonical gap checkpoint = %#v", checkpoint)
	}
}

func TestCanonicalContentConflictRollsBackPersistsEvidenceAndHalts(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2, txHash := testHash(230), testHash(231)
	nodeBlock := transferBlock(2, hash2, testHash(1), txHash)
	historyObservation := nodeBlock.Observations[0]
	historyObservation.ValueAtomic = "2000000000000000000"
	decoded, err := fixture.decoder.Decode(historyObservation)
	if err != nil {
		t.Fatal(err)
	}
	eventTime := nodeBlock.BlockTime
	historyTransaction, err := CanonicalTransaction(decoded, nil, &eventTime, "test-indexer:block:"+hash2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fixture.writer.Write(context.Background(), canonical.Batch{
		BlockchainID: fixture.blockchainID, AllowlistRevision: 1,
		Source: models.ChainEventSourceIndexer, Provider: "test-indexer",
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservedAt: time.Now().UTC(), ObservationMeta: json.RawMessage(`{"fixture":true}`),
		Transactions: []canonical.Transaction{historyTransaction},
	}); err != nil {
		t.Fatalf("seed conflicting history observation: %v", err)
	}
	fixture.source.setBlock(nodeBlock)
	fixture.source.setHeads(2, hash2)

	_, err = fixture.scanner.RunOnce(context.Background())
	var conflict *canonical.ContentConflictError
	if !errors.As(err, &conflict) || !conflict.Persisted {
		t.Fatalf("canonical conflict error = %#v / %v", conflict, err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 2 || checkpoint.HaltReason == nil || *checkpoint.HaltReason != "canonical_content_conflict" {
		t.Fatalf("conflict checkpoint = %#v", checkpoint)
	}
	var liveBlocks, conflicts, nodeObservations int64
	fixture.db.Model(&models.ChainBlock{}).Where("blockchain_id = ? AND position = 2", fixture.blockchainID).Count(&liveBlocks)
	fixture.db.Model(&models.ChainIngestConflict{}).Where("blockchain_id = ? AND event_key = ? AND status = 'open'", fixture.blockchainID, conflict.EventKey).Count(&conflicts)
	fixture.db.Model(&models.ChainEventObservation{}).Where("blockchain_id = ? AND source = 'node'", fixture.blockchainID).Count(&nodeObservations)
	if liveBlocks != 0 || conflicts != 1 || nodeObservations != 0 {
		t.Fatalf("conflict rollback blocks/conflicts/node-observations = %d/%d/%d", liveBlocks, conflicts, nodeObservations)
	}
}

// TestAStaleHeadHashIsRetriedNotHalted pins brief P1 item 7. Heads() and
// Block() are two reads, and an RPC pool or a lagging BSC/Tron/Bitcoin tip
// answers them a block apart routinely: the head says H1 at P, the block read
// at P is H2 — a good child of the anchor. That used to set halted_at, close
// the spend gate and wait for clear-halt. It is a retryable failure: the next
// cycle reads consistent heads and commits without an operator.
func TestAStaleHeadHashIsRetriedNotHalted(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, staleHead, hash2 := testHash(1), testHash(60), testHash(61)
	fixture.source.setHeads(2, staleHead)
	fixture.source.setBlock(emptyBlock(2, hash2, hash1))

	_, err := fixture.scanner.RunOnce(context.Background())
	if err == nil {
		t.Fatal("a head/block disagreement was committed without a consistent read")
	}
	if errors.Is(err, ErrHalted) {
		t.Fatalf("a stale tip halted the chain: %v", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.HaltedAt != nil || checkpoint.HaltReason != nil {
		t.Fatalf("checkpoint halted on a stale tip: %#v", checkpoint)
	}
	if checkpoint.NextPosition != 2 || checkpoint.LastError == nil ||
		*checkpoint.LastError != "node_head_hash_mismatch" || checkpoint.LeaseOwner != nil {
		t.Fatalf("stale-tip checkpoint = %#v", checkpoint)
	}

	fixture.source.setHeads(2, hash2)
	result, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("the cycle after a stale tip failed: %v", err)
	}
	if result.Outcome != OutcomeBlock || result.Position == nil || *result.Position != 2 {
		t.Fatalf("post-stale-tip result = %#v", result)
	}
	checkpoint = fixture.checkpoint(t)
	if checkpoint.NextPosition != 3 || checkpoint.LastBlockHash == nil ||
		*checkpoint.LastBlockHash != hash2 || checkpoint.ScannerStale || checkpoint.LastError != nil {
		t.Fatalf("checkpoint after the consistent read = %#v", checkpoint)
	}
}

// TestBrokenAncestryStillHaltsWhenTheHeadDisagrees is the other half: a
// retryable stale tip must not swallow a real inconsistency. A block at P
// whose parent this deployment never stored, with no common ancestor within
// MaxReorgDepth, still halts — through the reorg walk, which is the check
// that can actually tell a fork from a lagging tip.
func TestBrokenAncestryStillHaltsWhenTheHeadDisagrees(t *testing.T) {
	fixture := newScannerFixture(t, 1, nil)
	hash1, hash2 := testHash(1), testHash(62)
	fixture.source.setBlock(emptyBlock(2, hash2, hash1))
	fixture.source.setHeads(2, hash2)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	// The node disowns everything: block 1 under a hash never stored here,
	// block 3 with an unknown parent, and a head that disagrees with it.
	fixture.source.setBlock(emptyBlock(1, testHash(63), testHash(0)))
	fixture.source.setBlock(emptyBlock(3, testHash(64), testHash(65)))
	fixture.source.setHeads(3, testHash(66))

	if _, err := fixture.scanner.RunOnce(context.Background()); !errors.Is(err, ErrHalted) {
		t.Fatalf("broken ancestry error = %v, want a halt", err)
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 3 || checkpoint.HaltReason == nil || *checkpoint.HaltReason != "reorg_depth_exceeded" {
		t.Fatalf("broken ancestry checkpoint = %#v", checkpoint)
	}
}

type recordingProjector struct{}

func (recordingProjector) ReverseReorgTx(_ context.Context, tx *gorm.DB, transactionID uuid.UUID, _ time.Time) error {
	var row struct{ State models.ChainTransactionState }
	if err := tx.Model(&models.ChainTransaction{}).Select("state").Where("id = ?", transactionID).Scan(&row).Error; err != nil {
		return err
	}
	if row.State != models.ChainTransactionStateReverted {
		return errors.New("projector observed transaction before revert")
	}
	return tx.Exec("INSERT INTO test_reorg_projections (transaction_id) VALUES (?)", transactionID).Error
}

func TestConfirmedReorgProjectionIsAtomic(t *testing.T) {
	fixture := newScannerFixture(t, 8, recordingProjector{})
	if err := fixture.db.Exec("CREATE TABLE test_reorg_projections (transaction_id UUID PRIMARY KEY)").Error; err != nil {
		t.Fatal(err)
	}
	oldHash, txHash := testHash(70), testHash(701)
	fixture.source.setBlock(transferBlock(2, oldHash, testHash(1), txHash))
	fixture.source.setHeads(2, oldHash)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	confirmedAt := time.Now().UTC()
	if err := fixture.db.Model(&models.ChainTransaction{}).
		Where("blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, txHash).
		Updates(map[string]any{
			"state":                      models.ChainTransactionStateConfirmed,
			"current_confirmation_count": 1, "remaining_confirmation_count": 0,
			"progress_percent": 100, "processed_position": 2,
			"confirmed_at": confirmedAt, "scanner_stale": false,
			"confirmation_calculated_at": confirmedAt, "updated_at": confirmedAt,
		}).Error; err != nil {
		t.Fatalf("confirm transaction fixture: %v", err)
	}
	newHash2, hash3 := testHash(71), testHash(72)
	fixture.source.setBlock(emptyBlock(1, testHash(1), testHash(0)))
	fixture.source.setBlock(emptyBlock(2, newHash2, testHash(1)))
	fixture.source.setBlock(emptyBlock(3, hash3, newHash2))
	fixture.source.setHeads(3, hash3)

	result, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("confirmed reorg: %v", err)
	}
	if result.Outcome != OutcomeRewound {
		t.Fatalf("confirmed reorg result = %#v", result)
	}
	var transaction models.ChainTransaction
	if err := fixture.db.First(&transaction, "blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, txHash).Error; err != nil {
		t.Fatal(err)
	}
	var projections int64
	fixture.db.Table("test_reorg_projections").Where("transaction_id = ?", transaction.ID).Count(&projections)
	if transaction.State != models.ChainTransactionStateReverted || projections != 1 {
		t.Fatalf("reverted state/projections = %s/%d", transaction.State, projections)
	}
}

func emptyBlock(position uint64, hash, parent string) BlockEnvelope[testObservation] {
	return BlockEnvelope[testObservation]{
		Position: position, Hash: hash, ParentHash: parent,
		BlockTime: time.Unix(int64(position), 0).UTC(),
	}
}

func transferBlock(position uint64, hash, parent, txHash string) BlockEnvelope[testObservation] {
	to := testAddress(2)
	return BlockEnvelope[testObservation]{
		Position: position, Hash: hash, ParentHash: parent,
		BlockTime: time.Unix(int64(position), 0).UTC(),
		Observations: []testObservation{{
			TxHash: txHash, BlockHash: hash, BlockNumber: position, TransactionIndex: 0,
			From: testAddress(1), To: &to, ValueAtomic: "1000000000000000000",
			FeeAtomic: "21000000000000", Input: "0x", Succeeded: true,
		}},
	}
}

func testHash(value int) string {
	return fmt.Sprintf("0x%064x", value)
}

func testAddress(value int) string {
	return fmt.Sprintf("0x%040x", value)
}

// TestSkippedPositionAdvancesWithoutBreakingTheParentChain is the property that
// makes slot-based chains ingestible at all.
//
// Solana allocates a slot every ~400ms whether or not its leader produces a
// block, so empty slots are ordinary and permanent, and the next real block's
// parent hash names its nearest NON-skipped ancestor. Before this the scanner
// treated the gap as a read failure and never advanced — Solana ingestion would
// have halted within minutes of starting.
//
// Two things must hold, and the second is the subtle one: the cursor advances,
// AND last_block_hash keeps pointing at the last REAL block, because that is
// what the next real block's parent hash is compared against.
func TestSkippedPositionAdvancesWithoutBreakingTheParentChain(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, hash3 := testHash(1), testHash(3)

	// Position 2 holds no block. Position 3's parent is position 1 — the nearest
	// non-skipped ancestor — which is exactly the shape a slot chain produces.
	fixture.source.setBlockError(2, fmt.Errorf("%w: slot 2", ErrNoBlockAtPosition))
	fixture.source.setBlock(transferBlock(3, hash3, hash1, testHash(203)))
	fixture.source.setHeads(3, hash3)

	result, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("skipping an empty position failed: %v", err)
	}
	if result.Outcome != OutcomeSkipped {
		t.Fatalf("outcome = %q, want %q", result.Outcome, OutcomeSkipped)
	}
	if result.NextPosition != 3 {
		t.Fatalf("next position = %d, want 3", result.NextPosition)
	}

	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 3 {
		t.Fatalf("checkpoint did not advance past the empty position: %#v", checkpoint)
	}
	// THE ANCHOR MUST BE UNCHANGED. If the skip had written its own identity
	// here, position 3's parent-hash check would fail and the scanner would
	// declare a reorg that never happened.
	if checkpoint.LastBlockHash == nil || *checkpoint.LastBlockHash != hash1 {
		t.Fatalf("anchor = %v, want the last real block %s",
			checkpoint.LastBlockHash, hash1)
	}
	// And NO block row may exist for the skipped position: it has no on-chain
	// identity, and inventing one would put a hash in chain_blocks that no node
	// would ever confirm.
	var skippedBlocks int64
	fixture.db.Model(&models.ChainBlock{}).
		Where("blockchain_id = ? AND position = 2", fixture.blockchainID).
		Count(&skippedBlocks)
	if skippedBlocks != 0 {
		t.Fatalf("the skipped position materialized %d block rows", skippedBlocks)
	}

	// The next run must now commit position 3 against the preserved anchor.
	next, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("committing the block after a skip failed: %v", err)
	}
	if next.Outcome != OutcomeBlock || next.Position == nil || *next.Position != 3 {
		t.Fatalf("post-skip commit = %#v", next)
	}
}

// TestATransientReadFailureIsNotASkip is the safety side of the same feature.
//
// A Source that mapped an unreachable node, a pruned range or a transport error
// onto the skip sentinel would make the scanner walk past real blocks and lose
// every deposit inside them — silently, because skipping is a success. Only the
// explicit sentinel may advance the cursor.
func TestATransientReadFailureIsNotASkip(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash2 := testHash(2)
	fixture.source.setBlockError(2, errors.New("connection reset by peer"))
	fixture.source.setHeads(2, hash2)

	if _, err := fixture.scanner.RunOnce(context.Background()); err == nil {
		t.Fatal("a transport failure was treated as a successful skip")
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 2 {
		t.Fatalf("a failed read advanced the cursor to %d", checkpoint.NextPosition)
	}
}

// TestReorgWalksPastASkippedPositionInsteadOfHalting is the Solana case, and it
// is a total-outage bug rather than a corner one.
//
// Solana leaders skip slots constantly — a leader that produces nothing leaves
// its slot empty forever, which is why the forward path has OutcomeSkipped at
// all. The reorg walk had no such notion: it stepped tip-1, tip-2, … and halted
// with canonical_chain_gap the first time a position held no canonical block.
// So the FIRST fork on a healthy Solana network stopped the scanner dead, and
// with it every deposit and every settlement on the chain.
//
// The fixture is a chain with a hole in it: blocks at 1 and 3, nothing at 2,
// then a fork replacing 3.
func TestReorgWalksPastASkippedPositionInsteadOfHalting(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, oldHash3, newHash3, hash4 := testHash(1), testHash(30), testHash(31), testHash(40)

	// The fixture is already anchored at block 1. Position 2 permanently holds
	// no block and block 3 names block 1 as its parent — which is exactly how a
	// skipped slot presents: the next real block points past the hole.
	fixture.source.setBlock(emptyBlock(1, hash1, testHash(0)))
	fixture.source.setBlockError(2, ErrNoBlockAtPosition)
	fixture.source.setBlock(emptyBlock(3, oldHash3, hash1))
	fixture.source.setHeads(3, oldHash3)

	for step, want := range []Outcome{OutcomeSkipped, OutcomeBlock} {
		result, err := fixture.scanner.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("scan step %d: %v", step, err)
		}
		if result.Outcome != want {
			t.Fatalf("scan step %d outcome = %s, want %s", step, result.Outcome, want)
		}
	}

	// The fork. Block 3 is replaced; the common ancestor is block 1, which is
	// TWO positions below the tip but only ONE canonical block below it.
	fixture.source.setBlock(emptyBlock(3, newHash3, hash1))
	fixture.source.setBlock(emptyBlock(4, hash4, newHash3))
	fixture.source.setHeads(4, hash4)

	rewind, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("rewind across a skipped position: %v", err)
	}
	if rewind.Outcome != OutcomeRewound {
		t.Fatalf("outcome = %s, want a rewind; a halt here is the bug this test exists for",
			rewind.Outcome)
	}
	// Depth counts BLOCKS WALKED, not positions. One block (the orphaned 3) sat
	// above the ancestor even though two positions did.
	if rewind.ReorgDepth != 1 {
		t.Fatalf("reorg depth = %d, want 1 block walked", rewind.ReorgDepth)
	}
	if rewind.NextPosition != 2 {
		t.Fatalf("next position = %d, want 2 (resume just above the ancestor)",
			rewind.NextPosition)
	}

	checkpoint := fixture.checkpoint(t)
	if checkpoint.HaltedAt != nil {
		t.Fatalf("the scanner halted on a healthy skipped slot: %v", checkpoint.LastError)
	}
	if checkpoint.ScannerStale {
		t.Fatal("the reorg fence was left set after a successful rewind")
	}

	var orphaned models.ChainBlock
	if err := fixture.db.First(&orphaned,
		"blockchain_id = ? AND block_hash = ?", fixture.blockchainID, oldHash3).Error; err != nil {
		t.Fatalf("load the replaced block: %v", err)
	}
	if orphaned.Status != models.ChainBlockStatusOrphaned {
		t.Fatalf("replaced block status = %s, want orphaned", orphaned.Status)
	}
	// And block 1 survived: a walk that treated the hole as a fork boundary
	// would have rewound past it.
	var ancestor models.ChainBlock
	if err := fixture.db.First(&ancestor,
		"blockchain_id = ? AND block_hash = ?", fixture.blockchainID, hash1).Error; err != nil {
		t.Fatalf("load the common ancestor: %v", err)
	}
	if ancestor.Status != models.ChainBlockStatusCanonical {
		t.Fatalf("common ancestor status = %s, want canonical", ancestor.Status)
	}
}

// TestTwoSuccessiveRewindsExceedTheDepthClampTogether drives the cumulative
// rewind through the real scanner, which is the reorg row R3's four-form matrix
// still needed.
//
// MaxReorgDepth exists so a single rewind cannot walk back further than the
// deployment accepts, and the Bitcoin runtime pairs it with a required
// confirmation count above it so that — read one rewind at a time — no rewind can
// reach a confirmed transaction. That reasoning is what made the reorg row look
// safe by construction.
//
// It is not, and this is the proof rather than the argument. findCommonAncestor
// measures depth from lease.NextPosition-1, the CURRENT checkpoint head, and a
// successful rewind LOWERS that head while clearing scanner_stale, halted_at and
// halt_reason in the same statement. So the yardstick moves. Two rewinds of depth
// 1 each satisfy a clamp of 1 twice and walk back two blocks in total, and the
// second one reaches a transaction the first could not.
//
// The transaction here is CONFIRMED before the second rewind, so this also pins
// the property that makes the walk-back safe rather than merely bounded: a
// confirmed revert must be projected, never silently dropped. scanner.go refuses
// to revert a confirmed transaction at all when no projector is configured.
func TestTwoSuccessiveRewindsExceedTheDepthClampTogether(t *testing.T) {
	// Depth 1: every individual rewind is at the clamp's limit, so anything the
	// pair reaches is reached by the CUMULATIVE walk and not by one deep rewind.
	fixture := newScannerFixture(t, 1, recordingProjector{})
	if err := fixture.db.Exec(
		"CREATE TABLE test_reorg_projections (transaction_id UUID PRIMARY KEY)").Error; err != nil {
		t.Fatal(err)
	}

	// Block 1 is the anchor the fixture already provisioned — testHash(1). Giving
	// it a different hash here makes the ancestor walk run off a chain it has
	// never seen and halt with reorg_genesis_mismatch instead of rewinding.
	hash1, hash2, hash3 := testHash(1), testHash(81), testHash(82)
	txHash := testHash(801)
	// The transaction lands at position 2 and the chain reaches 3, so it holds a
	// confirmation the clamp of 1 is supposed to keep out of reach.
	fixture.source.setBlock(transferBlock(2, hash2, hash1, txHash))
	fixture.source.setBlock(emptyBlock(3, hash3, hash2))
	fixture.source.setHeads(3, hash3)
	// One cycle commits one block, so the checkpoint has to be DRAINED to the head
	// before a fork can be a fork: changing a block the scanner has not reached
	// yet is just a different block to commit, not a reorg.
	for cycle := 0; cycle < 4; cycle++ {
		result, err := fixture.scanner.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("initial scan cycle %d: %v", cycle, err)
		}
		if result.NextPosition == 4 {
			break
		}
	}
	if checkpoint := fixture.checkpoint(t); checkpoint.NextPosition != 4 {
		t.Fatalf("the initial scan stopped at next_position %d, want 4 (both blocks "+
			"committed)", checkpoint.NextPosition)
	}

	confirmedAt := time.Now().UTC()
	if err := fixture.db.Model(&models.ChainTransaction{}).
		Where("blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, txHash).
		Updates(map[string]any{
			"state":                      models.ChainTransactionStateConfirmed,
			"current_confirmation_count": 1, "remaining_confirmation_count": 0,
			"progress_percent": 100, "processed_position": 2,
			"confirmed_at": confirmedAt, "scanner_stale": false,
			"confirmation_calculated_at": confirmedAt, "updated_at": confirmedAt,
		}).Error; err != nil {
		t.Fatalf("confirm the transaction: %v", err)
	}

	// ── Rewind 1: the tip forks. Depth 1, head drops from 3 to 2. ───────────
	newHash3 := testHash(83)
	fixture.source.setBlock(emptyBlock(3, newHash3, hash2))
	fixture.source.setHeads(3, newHash3)
	first, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("first rewind: %v", err)
	}
	if first.Outcome != OutcomeRewound || first.ReorgDepth != 1 {
		t.Fatalf("first rewind = %#v, want a depth-1 rewind", first)
	}
	// The transaction is untouched, exactly as the clamp promises for ONE rewind.
	var afterFirst models.ChainTransaction
	if err := fixture.db.First(&afterFirst,
		"blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, txHash).Error; err != nil {
		t.Fatal(err)
	}
	if afterFirst.State != models.ChainTransactionStateConfirmed {
		t.Fatalf("one depth-1 rewind already moved the transaction to %s; this test "+
			"is about what TWO do", afterFirst.State)
	}
	// And the lane reports healthy again, which is what makes a second rewind
	// possible rather than blocked: the successful rewind cleared the staleness
	// that would otherwise have held the lane.
	if checkpoint := fixture.checkpoint(t); checkpoint.HaltedAt != nil {
		t.Fatalf("the first rewind left the lane halted (%#v); a halted lane cannot "+
			"perform the second rewind and the cumulative walk would be unreachable",
			checkpoint)
	}

	// ── Rewind 2: measured from the LOWERED head, another depth 1. ──────────
	newHash2 := testHash(84)
	fixture.source.setBlock(emptyBlock(2, newHash2, hash1))
	fixture.source.setBlock(emptyBlock(3, testHash(85), newHash2))
	fixture.source.setHeads(3, testHash(85))
	second, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("second rewind: %v", err)
	}
	if second.Outcome != OutcomeRewound || second.ReorgDepth != 1 {
		t.Fatalf("second rewind = %#v, want another depth-1 rewind", second)
	}

	var afterSecond models.ChainTransaction
	if err := fixture.db.First(&afterSecond,
		"blockchain_id = ? AND tx_hash = ?", fixture.blockchainID, txHash).Error; err != nil {
		t.Fatal(err)
	}
	if afterSecond.State != models.ChainTransactionStateReverted {
		t.Fatalf("after two depth-1 rewinds the transaction is %s; this test exists "+
			"to record that the cumulative walk-back DOES reach it, so if that is no "+
			"longer true the clamp became cumulative and this test should be "+
			"rewritten rather than deleted", afterSecond.State)
	}
	// The load-bearing half: a confirmed transaction reverted by the cumulative
	// walk is still PROJECTED, so its accounting is reversed rather than dropped.
	var projections int64
	fixture.db.Table("test_reorg_projections").
		Where("transaction_id = ?", afterSecond.ID).Count(&projections)
	if projections != 1 {
		t.Fatalf("the cumulative rewind reverted a confirmed transaction with %d "+
			"projections; its credit would stay on the books with no chain "+
			"transaction behind it", projections)
	}
}

// TestReorgWalkSkipsAnAncestorSlotTheNodeNoLongerHas is the confirmed-
// commitment Solana case. A block stored at slot S can be dropped by the
// cluster later — at `confirmed` a slot is not final — and the node then
// answers Header(S) with ErrSlotSkipped. The walk treated that as a read
// failure and failed with read_reorg_ancestor_failed on every cycle, forever,
// because the slot never gets a block again. "No block here" is the node
// disagreeing with the stored block, and the walk keeps descending, just as
// the forward path skips such a slot.
func TestReorgWalkSkipsAnAncestorSlotTheNodeNoLongerHas(t *testing.T) {
	fixture := newScannerFixture(t, 8, nil)
	hash1, old2, old3 := testHash(1), testHash(90), testHash(91)
	fixture.source.setBlock(emptyBlock(2, old2, hash1))
	fixture.source.setHeads(2, old2)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	fixture.source.setBlock(emptyBlock(3, old3, old2))
	fixture.source.setHeads(3, old3)
	if _, err := fixture.scanner.RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}

	// The fork: slot 2 is now empty, the new block 3 names block 1 as its
	// parent, and block 4 builds on it.
	new3, hash4 := testHash(92), testHash(93)
	fixture.source.setBlockError(2, ErrNoBlockAtPosition)
	fixture.source.setBlock(emptyBlock(3, new3, hash1))
	fixture.source.setBlock(emptyBlock(4, hash4, new3))
	fixture.source.setHeads(4, hash4)

	rewind, err := fixture.scanner.RunOnce(context.Background())
	if err != nil {
		t.Fatalf("rewind across a slot the node no longer has: %v", err)
	}
	if rewind.Outcome != OutcomeRewound || rewind.ReorgDepth != 2 || rewind.NextPosition != 2 {
		t.Fatalf("rewind = %#v, want two blocks walked back to block 1", rewind)
	}
	// The chain resumes on its own: skip the empty slot, commit the new 3.
	for step, want := range []Outcome{OutcomeSkipped, OutcomeBlock} {
		result, err := fixture.scanner.RunOnce(context.Background())
		if err != nil {
			t.Fatalf("post-rewind step %d: %v", step, err)
		}
		if result.Outcome != want {
			t.Fatalf("post-rewind step %d outcome = %s, want %s", step, result.Outcome, want)
		}
	}
	checkpoint := fixture.checkpoint(t)
	if checkpoint.NextPosition != 4 || checkpoint.LastBlockHash == nil || *checkpoint.LastBlockHash != new3 {
		t.Fatalf("checkpoint after resuming = %#v", checkpoint)
	}
}
