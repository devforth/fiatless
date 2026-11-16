package checkpointhealth_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/checkpointhealth"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

const testStream = "live:evm:canonical:v1"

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

type healthFixture struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	policyID     uuid.UUID
	blockID      uuid.UUID
	blockHash    string
	checkpointID uuid.UUID
}

func newHealthFixture(t *testing.T, db *gorm.DB, label string) healthFixture {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID: coinID, Code: "health-coin-" + label + "-" + uuid.NewString(),
		Name: "Health Coin", Symbol: "HLT", IsActive: true,
		CreatedAt: now.Add(-3 * time.Minute), UpdatedAt: now.Add(-3 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed health coin: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID: chainID, Code: "health-chain-" + label + "-" + uuid.NewString(),
		Name: "Health Chain", Symbol: "HLT", NativeCoinID: &coinID, IsActive: true,
		CreatedAt: now.Add(-3 * time.Minute), UpdatedAt: now.Add(-3 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed health chain: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID: blockchainID, ChainID: chainID, Name: "Health Network", Symbol: "HLT",
		Network:   models.BlockchainNetwork("HEALTH_" + strings.ToUpper(uuid.NewString())),
		CreatedAt: now.Add(-3 * time.Minute), UpdatedAt: now.Add(-3 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed health blockchain: %v", err)
	}
	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID, Revision: 1, Manifest: datatypes.JSON([]byte(`[]`)),
		AssetCount: 0, ContentHash: "health-allowlist-" + uuid.NewString(), CreatedBy: "watchdog-test",
		ActivatedAt: now.Add(-2 * time.Minute), CreatedAt: now.Add(-3 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed health allowlist: %v", err)
	}

	policyID := uuid.New()
	required := int64(5)
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicy{
		ID: policyID, BlockchainID: blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "watchdog-test", ChangeReason: "watchdog test policy",
		ActivatedAt: now.Add(-2 * time.Minute), CreatedAt: now.Add(-3 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed health confirmation policy: %v", err)
	}

	blockID := uuid.New()
	blockHash := "0x" + strings.Repeat("ab", 32)
	parentHash := "0x" + strings.Repeat("cd", 32)
	blockTime := now.Add(-2 * time.Minute)
	if err := db.Omit(clause.Associations).Create(&models.ChainBlock{
		ID: blockID, BlockchainID: blockchainID, Position: 99,
		BlockHash: &blockHash, ParentHash: &parentHash, BlockTime: &blockTime,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityProvisional,
		Metadata:  datatypes.JSON([]byte(`{"fixture":"checkpoint-health"}`)),
		CreatedAt: now.Add(-2 * time.Minute), UpdatedAt: now.Add(-2 * time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed health block: %v", err)
	}

	observed, safe, finalized, lag := int64(105), int64(104), int64(103), int64(6)
	observedHash := "0x" + strings.Repeat("01", 32)
	safeHash := "0x" + strings.Repeat("02", 32)
	finalizedHash := "0x" + strings.Repeat("03", 32)
	headsAt := now.Add(-10 * time.Second)
	lastSuccess := headsAt
	lastError := "previous transient error retained for audit"
	checkpointID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.ChainSyncCheckpoint{
		ID: checkpointID, BlockchainID: blockchainID, Stream: testStream,
		NextPosition: 100, LastBlockID: &blockID, LastBlockHash: &blockHash,
		AllowlistRevision: 1, Version: 7,
		ObservedPosition: &observed, ObservedHash: &observedHash,
		SafePosition: &safe, SafeHash: &safeHash,
		FinalizedPosition: &finalized, FinalizedHash: &finalizedHash,
		NodeHeadsObservedAt: &headsAt, LastSuccessfulScanAt: &lastSuccess,
		ScannerStale: false, ScannerLag: &lag, LastError: &lastError,
		CreatedAt: now.Add(-2 * time.Minute), UpdatedAt: now.Add(-time.Minute),
	}).Error; err != nil {
		t.Fatalf("seed health checkpoint: %v", err)
	}
	return healthFixture{
		db: db, blockchainID: blockchainID, policyID: policyID,
		blockID: blockID, blockHash: blockHash, checkpointID: checkpointID,
	}
}

func (f healthFixture) seedTransaction(t *testing.T, state models.ChainTransactionState) uuid.UUID {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	required, inclusion, requiredPosition := int64(5), int64(99), int64(103)
	current, remaining, progress, processed := int64(0), int64(5), int16(0), int64(99)
	var inclusionBlockID *uuid.UUID = &f.blockID
	var inclusionBlockHash *string = &f.blockHash
	var requiredPositionValue *int64 = &requiredPosition
	var confirmedAt, revertedAt *time.Time
	switch state {
	case models.ChainTransactionStateConfirming:
		current, remaining, progress, processed = 2, 3, 40, 100
	case models.ChainTransactionStateConfirmed:
		current, remaining, progress, processed = 5, 0, 100, 103
		confirmedAt = &now
	case models.ChainTransactionStateReverted:
		inclusionBlockID, inclusionBlockHash = nil, nil
		inclusion = 0
		requiredPositionValue = nil
		revertedAt = &now
	}
	var inclusionPosition *int64 = &inclusion
	if state == models.ChainTransactionStateReverted {
		inclusionPosition = nil
	}
	lag := int64(6)
	tx := models.ChainTransaction{
		ID: uuid.New(), BlockchainID: f.blockchainID, TxHash: "0x" + strings.ReplaceAll(uuid.NewString(), "-", ""),
		InclusionBlockID: inclusionBlockID, InclusionPosition: inclusionPosition, InclusionBlockHash: inclusionBlockHash,
		State: state, EffectivePolicyID: f.policyID, EffectivePolicyVersion: 1,
		ConfirmationMode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CurrentConfirmationCount: &current, RemainingConfirmationCount: &remaining,
		ProgressPercent: &progress, RequiredPosition: requiredPositionValue, ProcessedPosition: &processed,
		ConfirmationCalculatedAt: now.Add(-30 * time.Second), ScannerStale: false, ScannerLag: &lag,
		Metadata:    datatypes.JSON([]byte(`{"fixture":"checkpoint-health"}`)),
		ConfirmedAt: confirmedAt, RevertedAt: revertedAt,
		CreatedAt: now.Add(-time.Minute), UpdatedAt: now.Add(-30 * time.Second),
	}
	if err := f.db.Omit(clause.Associations).Create(&tx).Error; err != nil {
		t.Fatalf("seed %s transaction: %v", state, err)
	}
	return tx.ID
}

func (f healthFixture) setFresh(t *testing.T) {
	t.Helper()
	if err := f.db.Exec(`
		UPDATE chain_sync_checkpoints
		SET scanner_stale = FALSE,
		    last_successful_scan_at = clock_timestamp() - INTERVAL '10 seconds',
		    halted_at = NULL, halt_reason = NULL
		WHERE id = ?
	`, f.checkpointID).Error; err != nil {
		t.Fatalf("set fresh checkpoint: %v", err)
	}
}

func (f healthFixture) setExpired(t *testing.T) {
	t.Helper()
	if err := f.db.Exec(`
		UPDATE chain_sync_checkpoints
		SET scanner_stale = FALSE,
		    last_successful_scan_at = clock_timestamp() - INTERVAL '31 seconds',
		    halted_at = NULL, halt_reason = NULL
		WHERE id = ?
	`, f.checkpointID).Error; err != nil {
		t.Fatalf("set expired checkpoint: %v", err)
	}
}

type frozenCheckpoint struct {
	NextPosition       int64      `gorm:"column:next_position"`
	LastBlockID        *uuid.UUID `gorm:"column:last_block_id"`
	LastBlockHash      *string    `gorm:"column:last_block_hash"`
	AllowlistRevision  int64      `gorm:"column:allowlist_revision"`
	Version            int64      `gorm:"column:version"`
	ObservedPosition   *int64     `gorm:"column:observed_position"`
	ObservedHash       *string    `gorm:"column:observed_hash"`
	SafePosition       *int64     `gorm:"column:safe_position"`
	SafeHash           *string    `gorm:"column:safe_hash"`
	FinalizedPosition  *int64     `gorm:"column:finalized_position"`
	FinalizedHash      *string    `gorm:"column:finalized_hash"`
	NodeHeadsObserved  *time.Time `gorm:"column:node_heads_observed_at"`
	LastSuccessfulScan *time.Time `gorm:"column:last_successful_scan_at"`
	ScannerLag         *int64     `gorm:"column:scanner_lag"`
	UpdatedAt          time.Time  `gorm:"column:updated_at"`
}

type frozenTransaction struct {
	State                    models.ChainTransactionState `gorm:"column:state"`
	InclusionPosition        *int64                       `gorm:"column:inclusion_position"`
	CurrentConfirmationCount *int64                       `gorm:"column:current_confirmation_count"`
	RemainingCount           *int64                       `gorm:"column:remaining_confirmation_count"`
	ProgressPercent          *int16                       `gorm:"column:progress_percent"`
	RequiredPosition         *int64                       `gorm:"column:required_position"`
	ProcessedPosition        *int64                       `gorm:"column:processed_position"`
	CurrentPhase             *models.ConfirmationPhase    `gorm:"column:current_phase"`
	CalculatedAt             time.Time                    `gorm:"column:confirmation_calculated_at"`
	ScannerLag               *int64                       `gorm:"column:scanner_lag"`
	UpdatedAt                time.Time                    `gorm:"column:updated_at"`
}

func loadFrozenCheckpoint(t *testing.T, f healthFixture) frozenCheckpoint {
	t.Helper()
	var snapshot frozenCheckpoint
	if err := f.db.Raw(`
		SELECT next_position, last_block_id, last_block_hash, allowlist_revision, version,
		       observed_position, observed_hash, safe_position, safe_hash,
		       finalized_position, finalized_hash, node_heads_observed_at,
		       last_successful_scan_at, scanner_lag, updated_at
		FROM chain_sync_checkpoints WHERE id = ?
	`, f.checkpointID).Scan(&snapshot).Error; err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func loadFrozenTransaction(t *testing.T, db *gorm.DB, id uuid.UUID) frozenTransaction {
	t.Helper()
	var snapshot frozenTransaction
	if err := db.Raw(`
		SELECT state, inclusion_position, current_confirmation_count,
		       remaining_confirmation_count, progress_percent, required_position,
		       processed_position, current_phase, confirmation_calculated_at,
		       scanner_lag, updated_at
		FROM chain_transactions WHERE id = ?
	`, id).Scan(&snapshot).Error; err != nil {
		t.Fatal(err)
	}
	return snapshot
}

func assertStaleFlags(t *testing.T, f healthFixture, wantCheckpoint bool, transactions map[uuid.UUID]bool) {
	t.Helper()
	var checkpointStale bool
	if err := f.db.Raw("SELECT scanner_stale FROM chain_sync_checkpoints WHERE id = ?", f.checkpointID).
		Scan(&checkpointStale).Error; err != nil {
		t.Fatal(err)
	}
	if checkpointStale != wantCheckpoint {
		t.Fatalf("checkpoint scanner_stale = %t, want %t", checkpointStale, wantCheckpoint)
	}
	for id, want := range transactions {
		var stale bool
		if err := f.db.Raw("SELECT scanner_stale FROM chain_transactions WHERE id = ?", id).Scan(&stale).Error; err != nil {
			t.Fatal(err)
		}
		if stale != want {
			t.Fatalf("transaction %s scanner_stale = %t, want %t", id, stale, want)
		}
	}
}

func newWatchdog(t *testing.T, f healthFixture) *checkpointhealth.Watchdog {
	t.Helper()
	watchdog, err := checkpointhealth.NewWatchdog(f.db, f.blockchainID, testStream, 30*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	return watchdog
}

func TestNewWatchdogValidatesConfiguration(t *testing.T) {
	db := new(gorm.DB)
	validID := uuid.New()
	tests := []struct {
		name       string
		db         *gorm.DB
		network    uuid.UUID
		stream     string
		staleAfter time.Duration
	}{
		{name: "database", network: validID, stream: testStream, staleAfter: time.Second},
		{name: "blockchain", db: db, stream: testStream, staleAfter: time.Second},
		{name: "empty stream", db: db, network: validID, staleAfter: time.Second},
		{name: "whitespace stream", db: db, network: validID, stream: " ", staleAfter: time.Second},
		{name: "padded stream", db: db, network: validID, stream: " " + testStream, staleAfter: time.Second},
		{name: "long stream", db: db, network: validID, stream: strings.Repeat("s", 101), staleAfter: time.Second},
		{name: "zero interval", db: db, network: validID, stream: testStream},
		{name: "negative interval", db: db, network: validID, stream: testStream, staleAfter: -time.Second},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			if _, err := checkpointhealth.NewWatchdog(test.db, test.network, test.stream, test.staleAfter); err == nil {
				t.Fatal("NewWatchdog accepted invalid configuration")
			}
		})
	}
	if _, err := checkpointhealth.NewWatchdog(db, validID, testStream, time.Nanosecond); err != nil {
		t.Fatalf("NewWatchdog rejected positive sub-microsecond interval: %v", err)
	}
}

func TestRunOnceKeepsFreshCheckpointAndTransactionsHealthy(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := newHealthFixture(t, db, "fresh")
	txID := fixture.seedTransaction(t, models.ChainTransactionStateDetected)
	fixture.setFresh(t)
	checkpointBefore := loadFrozenCheckpoint(t, fixture)
	transactionBefore := loadFrozenTransaction(t, db, txID)

	result, err := newWatchdog(t, fixture).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != (checkpointhealth.Result{}) {
		t.Fatalf("fresh result = %#v", result)
	}
	assertStaleFlags(t, fixture, false, map[uuid.UUID]bool{txID: false})
	if after := loadFrozenCheckpoint(t, fixture); !reflect.DeepEqual(after, checkpointBefore) {
		t.Fatalf("fresh watchdog changed checkpoint progress:\nbefore=%#v\nafter=%#v", checkpointBefore, after)
	}
	if after := loadFrozenTransaction(t, db, txID); !reflect.DeepEqual(after, transactionBefore) {
		t.Fatalf("fresh watchdog changed transaction progress:\nbefore=%#v\nafter=%#v", transactionBefore, after)
	}
}

func TestRunOnceExpiresByDatabaseTimeAndIsIdempotent(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := newHealthFixture(t, db, "expired")
	detectedID := fixture.seedTransaction(t, models.ChainTransactionStateDetected)
	confirmingID := fixture.seedTransaction(t, models.ChainTransactionStateConfirming)
	fixture.setExpired(t)
	checkpointBefore := loadFrozenCheckpoint(t, fixture)
	detectedBefore := loadFrozenTransaction(t, db, detectedID)
	confirmingBefore := loadFrozenTransaction(t, db, confirmingID)

	result, err := newWatchdog(t, fixture).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != (checkpointhealth.Result{Stale: true, CheckpointWrites: 1, TransactionWrites: 2}) {
		t.Fatalf("expired result = %#v", result)
	}
	assertStaleFlags(t, fixture, true, map[uuid.UUID]bool{detectedID: true, confirmingID: true})
	if after := loadFrozenCheckpoint(t, fixture); !reflect.DeepEqual(after, checkpointBefore) {
		t.Fatalf("watchdog changed checkpoint progress:\nbefore=%#v\nafter=%#v", checkpointBefore, after)
	}
	if after := loadFrozenTransaction(t, db, detectedID); !reflect.DeepEqual(after, detectedBefore) {
		t.Fatalf("watchdog changed detected progress:\nbefore=%#v\nafter=%#v", detectedBefore, after)
	}
	if after := loadFrozenTransaction(t, db, confirmingID); !reflect.DeepEqual(after, confirmingBefore) {
		t.Fatalf("watchdog changed confirming progress:\nbefore=%#v\nafter=%#v", confirmingBefore, after)
	}

	second, err := newWatchdog(t, fixture).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if second != (checkpointhealth.Result{Stale: true}) {
		t.Fatalf("idempotent result = %#v", second)
	}
}

func TestRunOnceProjectsAlreadyStaleCheckpoint(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := newHealthFixture(t, db, "already-stale")
	txID := fixture.seedTransaction(t, models.ChainTransactionStateDetected)
	fixture.setFresh(t)
	if err := db.Exec("UPDATE chain_sync_checkpoints SET scanner_stale = TRUE WHERE id = ?", fixture.checkpointID).Error; err != nil {
		t.Fatal(err)
	}

	result, err := newWatchdog(t, fixture).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != (checkpointhealth.Result{Stale: true, TransactionWrites: 1}) {
		t.Fatalf("already-stale result = %#v", result)
	}
	assertStaleFlags(t, fixture, true, map[uuid.UUID]bool{txID: true})
}

// The scanner's claim skips a locked checkpoint and its run reads as another replica's: a watchdog with nothing to
// write, healthy or already projected, must take no lock, or every aligned tick costs the scanner a run.
func TestRunOnceWithNothingToWriteTakesNoCheckpointLock(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := newHealthFixture(t, db, "idle")
	txID := fixture.seedTransaction(t, models.ChainTransactionStateDetected)
	fixture.setFresh(t)
	besideTheScannersClaim := func(want checkpointhealth.Result) {
		t.Helper()
		claim := db.Begin()
		defer claim.Rollback()
		if err := claim.Exec(`SELECT id FROM chain_sync_checkpoints WHERE id = ? FOR NO KEY UPDATE`,
			fixture.checkpointID).Error; err != nil {
			t.Fatal(err)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		if result, err := newWatchdog(t, fixture).RunOnce(ctx); err != nil || result != want {
			t.Fatalf("beside the scanner's claim the watchdog gave %#v, %v, want %#v at once", result, err, want)
		}
	}
	besideTheScannersClaim(checkpointhealth.Result{})

	fixture.setExpired(t)
	if _, err := newWatchdog(t, fixture).RunOnce(context.Background()); err != nil {
		t.Fatal(err)
	}
	assertStaleFlags(t, fixture, true, map[uuid.UUID]bool{txID: true})
	besideTheScannersClaim(checkpointhealth.Result{Stale: true})
}

func TestRunOnceMarksHaltedCheckpointStale(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := newHealthFixture(t, db, "halted")
	txID := fixture.seedTransaction(t, models.ChainTransactionStateConfirming)
	fixture.setFresh(t)
	if err := db.Exec(`
		UPDATE chain_sync_checkpoints
		SET halted_at = clock_timestamp() - INTERVAL '1 second',
		    halt_reason = 'operator intervention required'
		WHERE id = ?
	`, fixture.checkpointID).Error; err != nil {
		t.Fatal(err)
	}
	before := loadFrozenCheckpoint(t, fixture)

	result, err := newWatchdog(t, fixture).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != (checkpointhealth.Result{Stale: true, CheckpointWrites: 1, TransactionWrites: 1}) {
		t.Fatalf("halted result = %#v", result)
	}
	assertStaleFlags(t, fixture, true, map[uuid.UUID]bool{txID: true})
	if after := loadFrozenCheckpoint(t, fixture); !reflect.DeepEqual(after, before) {
		t.Fatalf("halted watchdog changed checkpoint progress:\nbefore=%#v\nafter=%#v", before, after)
	}
}

func TestRunOnceMarksNeverSuccessfulCheckpointStale(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := newHealthFixture(t, db, "never-successful")
	txID := fixture.seedTransaction(t, models.ChainTransactionStateDetected)
	if err := db.Exec(`
		UPDATE chain_sync_checkpoints
		SET scanner_stale = FALSE, last_successful_scan_at = NULL,
		    halted_at = NULL, halt_reason = NULL
		WHERE id = ?
	`, fixture.checkpointID).Error; err != nil {
		t.Fatal(err)
	}

	result, err := newWatchdog(t, fixture).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != (checkpointhealth.Result{Stale: true, CheckpointWrites: 1, TransactionWrites: 1}) {
		t.Fatalf("never-successful result = %#v", result)
	}
	assertStaleFlags(t, fixture, true, map[uuid.UUID]bool{txID: true})
}

func TestRunOnceIsolatesNetworksAndTerminalStates(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	target := newHealthFixture(t, db, "target")
	other := newHealthFixture(t, db, "other")
	detectedID := target.seedTransaction(t, models.ChainTransactionStateDetected)
	confirmingID := target.seedTransaction(t, models.ChainTransactionStateConfirming)
	confirmedID := target.seedTransaction(t, models.ChainTransactionStateConfirmed)
	revertedID := target.seedTransaction(t, models.ChainTransactionStateReverted)
	otherDetectedID := other.seedTransaction(t, models.ChainTransactionStateDetected)
	target.setExpired(t)
	other.setExpired(t)

	result, err := newWatchdog(t, target).RunOnce(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if result != (checkpointhealth.Result{Stale: true, CheckpointWrites: 1, TransactionWrites: 2}) {
		t.Fatalf("isolated result = %#v", result)
	}
	assertStaleFlags(t, target, true, map[uuid.UUID]bool{
		detectedID: true, confirmingID: true, confirmedID: false, revertedID: false,
	})
	assertStaleFlags(t, other, false, map[uuid.UUID]bool{otherDetectedID: false})
}

func TestRunOnceRollsBackCheckpointWhenProjectionFails(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := newHealthFixture(t, db, "rollback")
	txID := fixture.seedTransaction(t, models.ChainTransactionStateDetected)
	fixture.setExpired(t)
	if err := db.Exec(`
		CREATE FUNCTION reject_test_stale_projection()
		RETURNS trigger LANGUAGE plpgsql AS $$
		BEGIN
		    RAISE EXCEPTION 'test projection failure';
		END;
		$$;
		CREATE TRIGGER reject_test_stale_projection
		BEFORE UPDATE OF scanner_stale ON chain_transactions
		FOR EACH ROW EXECUTE FUNCTION reject_test_stale_projection();
	`).Error; err != nil {
		t.Fatalf("install projection failure trigger: %v", err)
	}

	result, err := newWatchdog(t, fixture).RunOnce(context.Background())
	if err == nil || !strings.Contains(err.Error(), "test projection failure") {
		t.Fatalf("projection error = %v", err)
	}
	if result != (checkpointhealth.Result{}) {
		t.Fatalf("failed run leaked write counts: %#v", result)
	}
	assertStaleFlags(t, fixture, false, map[uuid.UUID]bool{txID: false})
}

func TestRunOnceRequiresProvisionedCheckpoint(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	watchdog, err := checkpointhealth.NewWatchdog(db, uuid.New(), testStream, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	_, err = watchdog.RunOnce(context.Background())
	if !errors.Is(err, checkpointhealth.ErrCheckpointUnavailable) {
		t.Fatalf("missing checkpoint error = %v", err)
	}
}
