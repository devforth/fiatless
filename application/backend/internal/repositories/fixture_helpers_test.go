package repositories_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"log/slog"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	chainevm "fiatless/internal/chainsync/evm"
	"fiatless/internal/chainsync/scan"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
	ethwallet "fiatless/pkg/blockchains/ethereum/utils/wallet"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func postgresCode(err error) string {
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		return postgresError.Code
	}
	return ""
}

func postgresConstraint(err error) string {
	var postgresError *pgconn.PgError
	if errors.As(err, &postgresError) {
		return postgresError.ConstraintName
	}
	return ""
}

func waitForSweepReservationLockWait(t *testing.T, db *gorm.DB, queryFragment string) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := db.Raw(`
			SELECT EXISTS (
				SELECT 1
				  FROM pg_stat_activity
				 WHERE datname = current_database()
				   AND pid <> pg_backend_pid()
				   AND state = 'active'
				   AND wait_event_type = 'Lock'
				   AND query LIKE ?
			)
		`, "%"+queryFragment+"%").Scan(&waiting).Error; err != nil {
			t.Fatalf("inspect sweep reservation lock waiter: %v", err)
		}
		if waiting {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("sweep reservation query containing %q did not wait on a lock", queryFragment)
}

func sweepScalar(t *testing.T, db *gorm.DB, query string, args ...any) int64 {
	t.Helper()
	var count int64
	if err := db.Raw(query, args...).Scan(&count).Error; err != nil {
		t.Fatalf("count: %v", err)
	}
	return count
}

func sweepScalarText(t *testing.T, db *gorm.DB, query string, args ...any) string {
	t.Helper()
	var value string
	if err := db.Raw(query, args...).Scan(&value).Error; err != nil {
		t.Fatal(err)
	}
	return value
}

// The lanes log through slog's default in tests.
func captureSweepLaneLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	var logs bytes.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return &logs
}

func erc20SweepUint256(value *big.Int) string {
	return evmConvergenceUint256Word(value.Text(16))
}

// Derived, not hardcoded: a gas top-up is signed by the treasury, so its key must be known.
var sweepTreasuryAddress = deriveSweepTreasuryAddress()

func deriveSweepTreasuryAddress() string {
	seed := sha256.Sum256([]byte("fiatless-sweep-fixture-treasury:v1"))
	privateKey, err := crypto.ToECDSA(seed[:])
	if err != nil {
		panic("derive sweep fixture treasury address: " + err.Error())
	}
	return strings.ToLower(crypto.PubkeyToAddress(privateKey.PublicKey).Hex())
}

func sweepFixtureKey(t *testing.T, label string) *ethwallet.EthereumWallet {
	t.Helper()
	seed := sha256.Sum256([]byte(label))
	privateKey, err := crypto.ToECDSA(seed[:])
	if err != nil {
		t.Fatalf("derive sweep fixture key %q: %v", label, err)
	}
	return ethwallet.NewEthereumWallet(privateKey)
}

// Index 0 is the shared treasury key, not meta-scoped; deposit wallets from index 1 are meta-scoped.
func sweepFixtureWalletSigner(
	t *testing.T,
	metaID uuid.UUID,
	index uint32,
) *ethwallet.EthereumWallet {
	t.Helper()
	if index == 0 {
		return sweepFixtureTreasurySigner(t)
	}
	return sweepFixtureKey(t, fmt.Sprintf(
		"fiatless-sweep-fixture-wallet:%s:%d", metaID, index,
	))
}

func sweepFixtureTreasurySigner(t *testing.T) *ethwallet.EthereumWallet {
	t.Helper()
	return sweepFixtureKey(t, "fiatless-sweep-fixture-treasury:v1")
}

func testSweepFeePolicy() evmoutbound.NetworkPolicy {
	return evmoutbound.NetworkPolicy{
		GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000,
		SlowFeeMultiplierBPS: 10_000, NormalFeeMultiplierBPS: 10_000,
		FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 100_000,
		MaximumFeePerGasAtomic: big.NewInt(1_000),
		MaximumTotalFeeAtomic:  big.NewInt(100_000_000),
	}
}

func newSweepDepositWallet(t *testing.T, db *gorm.DB, fixture outboundAssetFixture) models.DepositWallet {
	t.Helper()
	createdAt := time.Now().UTC().Add(-time.Minute).Truncate(time.Microsecond)
	completedAt := createdAt.Add(time.Second)
	metadata := sweepWalletMeta(t, db, fixture.BlockchainID)
	var index uint32
	if err := db.Raw(`SELECT COALESCE(MAX("index"), 0) + 1 FROM wallets WHERE meta_id = ?`, metadata.ID).
		Scan(&index).Error; err != nil {
		t.Fatalf("allocate sweep wallet index: %v", err)
	}
	address := strings.ToLower(sweepFixtureWalletSigner(t, metadata.ID, index).GetAddress().Hex())
	path := fmt.Sprintf("m/44'/60'/0'/0/%d", index)
	walletID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID: walletID, Address: address, MetaID: metadata.ID, Index: index,
		DerivationPath: path, CreatedAt: createdAt, UpdatedAt: createdAt,
	}).Error; err != nil {
		t.Fatalf("create allocated sweep wallet: %v", err)
	}
	addressType := "evm_hex"
	wallet := models.DepositWallet{
		ID: uuid.New(), BlockchainID: fixture.BlockchainID,
		WalletID: &walletID, ExternalID: "sweep-" + uuid.NewString(),
		RequestedAddressType: addressType, ActualAddressType: &addressType, Address: &address,
		Status: models.DepositWalletStatusActive, HistorySyncStatus: models.DepositHistorySyncStatusCompleted,
		HistorySyncCompletedAt: &completedAt, MaxAttempts: 10,
		RequestedBy: "sweep-foundation-test", CompletedAt: &completedAt,
		CreatedAt: createdAt, UpdatedAt: completedAt,
	}
	if err := db.Omit(clause.Associations).Create(&wallet).Error; err != nil {
		t.Fatalf("create deposit wallet: %v", err)
	}
	for _, assetID := range []uuid.UUID{fixture.NativeAssetID, fixture.TokenAssetID} {
		// The asset's adopted revision: 1 until a test adopts another, after which an older one is refused as stale.
		var revision int64
		if err := db.Raw(`SELECT allowlist_revision FROM chain_asset_states WHERE chain_asset_id = ?`, assetID).
			Scan(&revision).Error; err != nil {
			t.Fatalf("read the asset's allowlist revision: %v", err)
		}
		if err := db.Omit(clause.Associations).Create(&models.DepositWalletRequestedAsset{
			DepositWalletID: wallet.ID, BlockchainID: fixture.BlockchainID,
			ChainAssetID: assetID, AllowlistRevision: revision, CreatedAt: createdAt,
		}).Error; err != nil {
			t.Fatalf("create sweep requested asset: %v", err)
		}
	}
	return wallet
}

func sweepWalletMeta(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) models.WalletMeta {
	t.Helper()
	var metadata models.WalletMeta
	result := db.Where("blockchain_id = ? AND main_wallet = ?", blockchainID, sweepTreasuryAddress).
		Take(&metadata)
	if result.Error == nil {
		return metadata
	}
	if !errors.Is(result.Error, gorm.ErrRecordNotFound) {
		t.Fatalf("load sweep wallet metadata: %v", result.Error)
	}
	metadata = models.WalletMeta{
		ID: uuid.New(), MainWallet: sweepTreasuryAddress, BlockchainID: blockchainID,
	}
	if err := db.Omit(clause.Associations).Create(&metadata).Error; err != nil {
		t.Fatalf("create sweep wallet metadata: %v", err)
	}
	// Not decoration: custody identity refuses a treasury signer without this index-0 wallet row.
	treasuryCreatedAt := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Microsecond)
	if err := db.Omit(clause.Associations).Create(&models.Wallet{
		ID:      uuid.New(),
		Address: sweepTreasuryAddress,
		MetaID:  metadata.ID,
		Index:   0,
		// Must equal ChainSignerBinding.MainDerivationPath, or the reconstructed identity will not match.
		DerivationPath: "m/44'/60'/0'/0/0",
		CreatedAt:      treasuryCreatedAt, UpdatedAt: treasuryCreatedAt,
	}).Error; err != nil {
		t.Fatalf("create sweep treasury wallet: %v", err)
	}
	return metadata
}

func ensureSweepFixtureEnabled(t *testing.T, db *gorm.DB, fixture outboundAssetFixture) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	runtimeIdentity := models.ChainRuntimeIdentity{
		BlockchainID: fixture.BlockchainID, Namespace: "eip155", Reference: "8453",
		ActivatedAt: now, CreatedBy: "sweep-foundation-test",
		ChangeReason: "test fixture", CreatedAt: now,
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).
		Omit(clause.Associations).Create(&runtimeIdentity).Error; err != nil {
		t.Fatalf("create sweep runtime identity: %v", err)
	}
	binding := models.ChainSignerBinding{
		BlockchainID: fixture.BlockchainID, SignerProfile: "sweep-foundation",
		DerivationScheme: "bip44", CoinType: 60, MainAddress: sweepTreasuryAddress,
		MainDerivationPath: "m/44'/60'/0'/0/0", ActivatedAt: now,
		CreatedBy: "sweep-foundation-test", ChangeReason: "test fixture", CreatedAt: now,
	}
	if err := db.Clauses(clause.OnConflict{DoNothing: true}).
		Omit(clause.Associations).Create(&binding).Error; err != nil {
		t.Fatalf("create sweep signer binding: %v", err)
	}
	result := db.Model(&models.ChainAssetState{}).
		Where("blockchain_id = ? AND chain_asset_id IN ?", fixture.BlockchainID,
			[]uuid.UUID{fixture.NativeAssetID, fixture.TokenAssetID}).
		Updates(map[string]any{"sweep_enabled": true, "updated_at": now})
	if result.Error != nil || result.RowsAffected != 2 {
		t.Fatalf("enable sweep fixture: rows=%d err=%v", result.RowsAffected, result.Error)
	}
}

// The drain world as the canonical scanner reads it. A block's sends land once, at its first read; a sibling chain
// carries the same transactions under its own hashes.
type drainSource struct {
	world  *drainWorld
	mu     sync.Mutex
	blocks map[int64][]chainevm.Observation
	// A send whose logs it drops: a token call that succeeded and moved nothing.
	logless string
	// Rewrites each observation as it is read; it replaces a slice it changes, never writes into it.
	edit func(*chainevm.Observation)
}

func drainHeader(header *types.Header) scan.BlockHeader {
	return scan.BlockHeader{
		Position: header.Number.Uint64(), Hash: strings.ToLower(header.Hash().Hex()),
		ParentHash: strings.ToLower(header.ParentHash.Hex()), BlockTime: time.Unix(int64(header.Time), 0).UTC(),
	}
}

func (s *drainSource) Heads(context.Context) (scan.Heads, error) {
	head := drainHeader(s.world.Header(s.world.Head()))
	return scan.Heads{Observed: scan.Head{Position: head.Position, Hash: head.Hash}, ObservedAt: time.Now().UTC()}, nil
}

func (s *drainSource) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	return drainHeader(s.world.Header(int64(position))), nil
}

func (s *drainSource) Block(_ context.Context, position uint64) (scan.BlockEnvelope[chainevm.Observation], error) {
	at := int64(position)
	if at > s.world.Head() {
		return scan.BlockEnvelope[chainevm.Observation]{}, fmt.Errorf("the drain world has no block %d yet", at)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	observations, read := s.blocks[at]
	if !read {
		logIndex := uint64(0)
		for index, send := range s.world.takeBlock(at) {
			observation, err := s.world.land(at, send, uint64(index), &logIndex)
			if err != nil {
				return scan.BlockEnvelope[chainevm.Observation]{}, err
			}
			observations = append(observations, observation)
		}
		s.blocks[at] = observations
	}
	header := drainHeader(s.world.Header(at))
	envelope := scan.BlockEnvelope[chainevm.Observation]{
		Position: position, Hash: header.Hash, ParentHash: header.ParentHash, BlockTime: header.BlockTime,
	}
	for _, observation := range observations {
		observation.BlockHash, observation.BlockNumber = header.Hash, position
		if observation.TxHash == s.logless {
			observation.Logs = nil
		}
		if s.edit != nil {
			s.edit(&observation)
		}
		envelope.Observations = append(envelope.Observations, observation)
	}
	return envelope, nil
}

// The production scanner over the drain world, with the confirmation worker projecting its rewinds.
func (f *drainFixture) canonicalScanner(t *testing.T) *scan.Scanner[chainevm.Observation] {
	t.Helper()
	return f.canonicalScannerOver(t, &drainSource{world: f.world, blocks: map[int64][]chainevm.Observation{}})
}

func (f *drainFixture) canonicalScannerOver(t *testing.T, source *drainSource) *scan.Scanner[chainevm.Observation] {
	t.Helper()
	scanner, err := scan.NewScanner[chainevm.Observation](f.db, scan.Envelopes[chainevm.Observation](source),
		f.scanner.decoder, f.scanner.writer, scan.Config{
			Stream: chainevm.Stream, BlockchainID: f.asset.BlockchainID, AllowlistRevision: drainRevision,
			Owner: "drain-canonical-scanner", Provider: "drain", LeaseDuration: time.Minute, MaxReorgDepth: 64,
			ReorgProjector: f.confirmations, AddressMode: canonical.AddressCaseInsensitive,
		})
	if err != nil {
		t.Fatal(err)
	}
	return scanner
}

func (f *drainFixture) payoutConfirmed(t *testing.T, id uuid.UUID) bool {
	t.Helper()
	return f.scalar(t, `SELECT count(*) FROM withdrawals WHERE id = ? AND status = 'confirmed'`, id) == 1
}

func (f *drainFixture) payoutReport(t *testing.T, id uuid.UUID) string {
	t.Helper()
	var row struct {
		Status   string `gorm:"column:status"`
		Attempts int    `gorm:"column:attempt_count"`
		Error    string `gorm:"column:error"`
		Failure  string `gorm:"column:failure"`
	}
	if err := f.db.Raw(`
		SELECT status, attempt_count, COALESCE(last_error, '') AS error, COALESCE(failure_code, '') AS failure
		  FROM withdrawals WHERE id = ?`, id).Scan(&row).Error; err != nil {
		t.Fatal(err)
	}
	return fmt.Sprintf("payout %s attempts=%d last_error=%q failure=%q", row.Status, row.Attempts, row.Error, row.Failure)
}

// Treasury nonces mined at position that the gateway never allocated, as a wallet holding the treasury key sends them.
func (w *drainWorld) minedFromTreasury(t *testing.T, position int64, count uint64) {
	t.Helper()
	treasury := common.HexToAddress(sweepTreasuryAddress)
	w.mu.Lock()
	defer w.mu.Unlock()
	for nonce := range count {
		signed, err := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce: nonce, GasPrice: big.NewInt(drainGasPrice), Gas: drainNativeGas, To: &treasury, Value: new(big.Int),
		}), types.LatestSignerForChainID(big.NewInt(drainChainID)), sweepFixtureTreasurySigner(t).GetPrivateKey())
		if err != nil {
			t.Fatal(err)
		}
		w.sent = append(w.sent, signed)
		w.landed[signed.Hash()] = position
	}
}

// The treasury's nonces 0-2 mined at block 1 outside the gateway, whose cursor stands at 2: the gateway's own two sends
// and one an operator made by hand. The node's pending count is fresh, at 3, and no payout is queued.
func (f *drainFixture) outsideNonceAboveTheCursor(t *testing.T) {
	t.Helper()
	f.world.minedFromTreasury(t, 1, 3)
	f.world.mu.Lock()
	f.world.nonces[common.HexToAddress(sweepTreasuryAddress)] = 3
	f.world.mu.Unlock()
	testutil.MustExec(t, f.db, `
		INSERT INTO evm_account_nonce_states (id, blockchain_id, address, next_nonce, version)
		VALUES (?, ?, ?, 2, 0)`,
		uuid.New(), f.asset.BlockchainID, sweepTreasuryAddress)
}
