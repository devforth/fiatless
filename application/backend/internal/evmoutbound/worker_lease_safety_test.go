package evmoutbound

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/withdrawal"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

func TestNewWorkerWithConfigRejectsBroadcastPersistenceLeaseOverlap(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	networks := map[uuid.UUID]Network{
		fixture.blockchainID: {
			Provider: preparationProviderID,
			Node: &fakeOutboundNode{
				nonce: 0, gasPrice: big.NewInt(1_000_000_000),
			},
			Signer: testWallet(t, "1111111111111111111111111111111111111111111111111111111111111111"),
			Policy: testOutboundPolicy(),
		},
	}
	for _, broadcastTimeout := range []time.Duration{time.Second, 1500 * time.Millisecond} {
		_, err := NewWorkerWithConfig(fixture.store, WorkerConfig{
			Owner: "lease-budget-worker", LeaseDuration: 6 * time.Second,
			ObservationTimeout: 500 * time.Millisecond,
			BroadcastTimeout:   broadcastTimeout, RetryDelay: time.Second, ReorgDepth: testReorgDepth,
		}, networks)
		if err == nil ||
			!strings.Contains(err.Error(), "invalid EVM withdrawal worker configuration") {
			t.Fatalf("broadcast timeout %s plus persistence budget >= 6s lease: err = %v, "+
				"want the worker-configuration refusal", broadcastTimeout, err)
		}
	}
}

func TestWorkerDoesNotSendAfterPostPrepareLeaseLossAndRoutesEvidence(t *testing.T) {
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{nonce: 0, gasPrice: big.NewInt(1_000_000_000)}
	const leaseDuration = 5500 * time.Millisecond
	locker := &queuedLeaseLockerSigner{
		TransactionSigner: testWallet(t, "1111111111111111111111111111111111111111111111111111111111111111"),
		db:                fixture.db, withdrawalID: withdrawalID,
		holdDuration: leaseDuration + 200*time.Millisecond,
		done:         make(chan error, 1),
	}
	renewAfterTheQueuedLock(t, fixture.db, func() chan struct{} { return locker.locked })
	worker, err := NewWorkerWithConfig(fixture.store, WorkerConfig{
		Owner: "post-prepare-lease-worker", LeaseDuration: leaseDuration,
		ObservationTimeout: 250 * time.Millisecond,
		BroadcastTimeout:   250 * time.Millisecond, RetryDelay: time.Second, ReorgDepth: testReorgDepth,
	}, map[uuid.UUID]Network{
		fixture.blockchainID: {
			Provider: preparationProviderID, Node: node,
			Signer: locker, Policy: testOutboundPolicy(),
		},
	})
	if err != nil {
		t.Fatalf("new post-prepare lease worker: %v", err)
	}

	err = worker.ProcessNext(t.Context())
	if !errors.Is(err, ErrLeaseLost) {
		t.Fatalf("post-prepare renewal error = %v, want ErrLeaseLost", err)
	}
	if lockerErr := <-locker.done; lockerErr != nil {
		t.Fatalf("queued lease locker: %v", lockerErr)
	}
	if len(node.sent) != 0 {
		t.Fatalf("network sends after lease loss = %d, want 0", len(node.sent))
	}

	var withdrawalRow models.Withdrawal
	if err := fixture.db.First(&withdrawalRow, "id = ?", withdrawalID).Error; err != nil {
		t.Fatalf("load post-prepare lease-loss withdrawal: %v", err)
	}
	if withdrawalRow.Status != models.WithdrawalStatusSigning {
		t.Fatalf("post-prepare lease-loss withdrawal status = %s, want signing for reconciliation", withdrawalRow.Status)
	}
	if got := count(t, fixture, &SignedTransactionIntent{}, "withdrawal_id = ?", withdrawalID); got != 1 {
		t.Fatalf("signed intents after lease loss = %d, want 1", got)
	}
	if got := count(t, fixture, &OutboundBroadcastAttempt{}, "withdrawal_id = ? AND status = 'ambiguous'", withdrawalID); got != 1 {
		t.Fatalf("ambiguous attempts after lease loss = %d, want 1", got)
	}
	if got := count(t, fixture, &OutboundReconciliationCase{}, "withdrawal_id = ? AND status = 'pending'", withdrawalID); got != 1 {
		t.Fatalf("reconciliation cases after lease loss = %d, want 1", got)
	}
	if got := count(t, fixture, &EVMNonceAllocation{}, "withdrawal_id = ? AND status = 'reconciliation_required'", withdrawalID); got != 1 {
		t.Fatalf("reconciliation nonce allocations after lease loss = %d, want 1", got)
	}
	if got := count(t, fixture, &WithdrawalReservation{}, "withdrawal_id = ? AND status = 'active'", withdrawalID); got != 2 {
		t.Fatalf("active holds after lease loss = %d, want 2", got)
	}
	var safeCode string
	if err := fixture.db.Raw(`
		SELECT safe_error_code
		  FROM outbound_broadcast_attempts
		 WHERE withdrawal_id = ?
	`, withdrawalID).Scan(&safeCode).Error; err != nil {
		t.Fatalf("load interrupted attempt code: %v", err)
	}
	if safeCode != "worker_interrupted_after_signing" {
		t.Fatalf("interrupted attempt safe code = %q", safeCode)
	}
}

func TestWorkerDoesNotSendAfterScannerFenceQueuesDuringPreparation(t *testing.T) {
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{nonce: 0, gasPrice: big.NewInt(1_000_000_000)}
	fencer := &queuedCheckpointFencerSigner{
		TransactionSigner: testWallet(t, "1111111111111111111111111111111111111111111111111111111111111111"),
		db:                fixture.db, blockchainID: fixture.blockchainID,
		done: make(chan error, 1),
	}
	renewAfterTheQueuedLock(t, fixture.db, func() chan struct{} { return fencer.locked })
	worker := nativeWorker(t, fixture, node)
	network := worker.networks[fixture.blockchainID]
	network.Signer = fencer
	worker.networks[fixture.blockchainID] = network

	if err := worker.ProcessNext(t.Context()); err != nil {
		t.Fatalf("process checkpoint-fenced withdrawal: %v", err)
	}
	if err := <-fencer.done; err != nil {
		t.Fatalf("queued checkpoint fencer: %v", err)
	}
	if len(node.sent) != 0 {
		t.Fatalf("network sends after scanner fence = %d, want 0", len(node.sent))
	}
	var checkpoint models.ChainSyncCheckpoint
	if err := fixture.db.First(
		&checkpoint, "blockchain_id = ? AND stream = ?", fixture.blockchainID, "live:evm:canonical:v1",
	).Error; err != nil {
		t.Fatal(err)
	}
	if !checkpoint.ScannerStale || checkpoint.LastError == nil || *checkpoint.LastError != "reorg_projection_pending" {
		t.Fatalf("queued scanner fence checkpoint = %#v", checkpoint)
	}
	if got := count(t, fixture, &OutboundBroadcastAttempt{},
		"withdrawal_id = ? AND status = 'rejected' AND safe_error_code = ?",
		withdrawalID, canonicalSendDeferredCode); got != 1 {
		t.Fatalf("checkpoint-fenced no-send attempts = %d, want 1", got)
	}
	if got := count(t, fixture, &OutboundReconciliationCase{}, "withdrawal_id = ? AND status = 'pending'", withdrawalID); got != 1 {
		t.Fatalf("checkpoint-fenced reconciliation cases = %d, want 1", got)
	}
}

func TestWorkerCanceledPrepareUsesFreshPersistenceContext(t *testing.T) {
	t.Parallel()
	fixture := seedPreparationFixture(t)
	withdrawalID := createPreparationWithdrawal(t, fixture, fixture.nativeAssetID, "1.0")
	fundPreparationAccount(t, fixture, fixture.nativeAssetID, "5")
	node := &fakeOutboundNode{nonce: 0, gasPrice: big.NewInt(1_000_000_000)}
	ctx, cancel := context.WithCancel(t.Context())
	signer := &cancelingPrepareSigner{
		TransactionSigner: testWallet(t, "1111111111111111111111111111111111111111111111111111111111111111"),
		cancel:            cancel,
	}
	worker, err := newWorker(fixture.store, "canceled-prepare-worker", 2*time.Minute, time.Second,
		map[uuid.UUID]Network{
			fixture.blockchainID: {
				Provider: preparationProviderID, Node: node,
				Signer: signer, Policy: testOutboundPolicy(),
			},
		})
	if err != nil {
		t.Fatalf("new canceled-prepare worker: %v", err)
	}
	if err := worker.ProcessNext(ctx); err != nil {
		t.Fatalf("canceled prepare cleanup: %v", err)
	}
	if !errors.Is(ctx.Err(), context.Canceled) {
		t.Fatalf("prepare context error = %v, want canceled", ctx.Err())
	}
	if len(node.sent) != 0 {
		t.Fatalf("network sends after canceled prepare = %d, want 0", len(node.sent))
	}

	var withdrawalRow models.Withdrawal
	if err := fixture.db.First(&withdrawalRow, "id = ?", withdrawalID).Error; err != nil {
		t.Fatalf("load canceled-prepare withdrawal: %v", err)
	}
	if withdrawalRow.Status != models.WithdrawalStatusFailed || withdrawalRow.FailureCode == nil ||
		*withdrawalRow.FailureCode != "signing_failed" {
		t.Fatalf("canceled-prepare state = %s/%v, want failed/signing_failed", withdrawalRow.Status, withdrawalRow.FailureCode)
	}
	if got := count(t, fixture, &SignedTransactionIntent{}, "withdrawal_id = ?", withdrawalID); got != 0 {
		t.Fatalf("signed intents after canceled prepare = %d, want 0", got)
	}
	if got := count(t, fixture, &WithdrawalReservation{}, "withdrawal_id = ?", withdrawalID); got != 0 {
		t.Fatalf("reservations after canceled prepare = %d, want 0", got)
	}
}

type queuedLeaseLockerSigner struct {
	withdrawal.TransactionSigner
	db           *gorm.DB
	withdrawalID uuid.UUID
	holdDuration time.Duration
	done         chan error
	// Set while signing; closed once the locker holds the row.
	locked chan struct{}
}

type queuedCheckpointFencerSigner struct {
	withdrawal.TransactionSigner
	db           *gorm.DB
	blockchainID uuid.UUID
	done         chan error
	// Another write that queues behind the preparation instead of the checkpoint fence.
	write func(*gorm.DB) error
	// Set while signing; closed once the fence or the write holds its row.
	locked chan struct{}
}

// Once the preparation commits, the worker's next statement, its renewal, can overtake the session queued behind
// it; it waits until that session holds its lock, as each scenario means.
func renewAfterTheQueuedLock(t *testing.T, db *gorm.DB, locked func() chan struct{}) {
	t.Helper()
	if err := db.Callback().Row().Before("gorm:row").Register("test:renew-after-the-queued-lock", func(tx *gorm.DB) {
		if held := locked(); held != nil && strings.Contains(tx.Statement.SQL.String(), "SET lease_expires_at = GREATEST(") {
			<-held
		}
	}); err != nil {
		t.Fatal(err)
	}
}

func (signer *queuedCheckpointFencerSigner) SignTransaction(
	tx *types.Transaction,
	chainID *big.Int,
) (*types.Transaction, error) {
	signed, err := signer.TransactionSigner.SignTransaction(tx, chainID)
	if err != nil {
		return nil, err
	}
	backendPID := make(chan int, 1)
	locked := make(chan struct{})
	signer.locked = locked
	held := sync.OnceFunc(func() { close(locked) })
	go func() {
		defer held()
		signer.done <- signer.db.Transaction(func(fencer *gorm.DB) error {
			var pid int
			if err := fencer.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
				return err
			}
			backendPID <- pid
			if signer.write != nil {
				err := signer.write(fencer)
				held()
				return err
			}
			// As the scanner fences: the row locked FOR UPDATE, then marked.
			if err := fencer.Exec(`SELECT id FROM chain_sync_checkpoints WHERE blockchain_id = ? AND stream = ? FOR UPDATE`,
				signer.blockchainID, "live:evm:canonical:v1").Error; err != nil {
				return err
			}
			held()
			result := fencer.Model(&models.ChainSyncCheckpoint{}).
				Where("blockchain_id = ? AND stream = ?", signer.blockchainID, "live:evm:canonical:v1").
				Updates(map[string]any{
					"scanner_stale": true, "scanner_lag": nil,
					"last_error": "reorg_projection_pending", "updated_at": gorm.Expr("clock_timestamp()"),
				})
			if result.Error != nil {
				return result.Error
			}
			if result.RowsAffected != 1 {
				return errors.New("checkpoint fencer updated no row")
			}
			return nil
		})
	}()

	pid := <-backendPID
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := signer.db.Raw(`
			SELECT COALESCE(wait_event_type = 'Lock', false)
			  FROM pg_stat_activity
			 WHERE pid = ?
		`, pid).Scan(&waiting).Error; err != nil {
			return nil, err
		}
		if waiting {
			return signed, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil, errors.New("checkpoint-fencing test session did not queue behind preparation")
}

func (signer *queuedLeaseLockerSigner) SignTransaction(
	tx *types.Transaction,
	chainID *big.Int,
) (*types.Transaction, error) {
	signed, err := signer.TransactionSigner.SignTransaction(tx, chainID)
	if err != nil {
		return nil, err
	}
	backendPID := make(chan int, 1)
	locked := make(chan struct{})
	signer.locked = locked
	held := sync.OnceFunc(func() { close(locked) })
	go func() {
		defer held()
		signer.done <- signer.db.Transaction(func(locker *gorm.DB) error {
			var pid int
			if err := locker.Raw("SELECT pg_backend_pid()").Scan(&pid).Error; err != nil {
				return err
			}
			backendPID <- pid
			if err := locker.Exec(`
				SELECT id FROM withdrawals WHERE id = ? FOR UPDATE
			`, signer.withdrawalID).Error; err != nil {
				return err
			}
			held()
			if err := locker.Exec("SELECT pg_sleep(?)", signer.holdDuration.Seconds()).Error; err != nil {
				return err
			}
			return locker.Exec(`
				UPDATE withdrawals SET updated_at = clock_timestamp() WHERE id = ?
			`, signer.withdrawalID).Error
		})
	}()

	pid := <-backendPID
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		var waiting bool
		if err := signer.db.Raw(`
			SELECT COALESCE(wait_event_type = 'Lock', false)
			  FROM pg_stat_activity
			 WHERE pid = ?
		`, pid).Scan(&waiting).Error; err != nil {
			return nil, err
		}
		if waiting {
			return signed, nil
		}
		time.Sleep(10 * time.Millisecond)
	}
	return nil, errors.New("lease-locking test session did not queue behind preparation")
}

type cancelingPrepareSigner struct {
	withdrawal.TransactionSigner
	cancel context.CancelFunc
}

func (signer *cancelingPrepareSigner) SignTransaction(
	*types.Transaction,
	*big.Int,
) (*types.Transaction, error) {
	signer.cancel()
	return nil, errors.New("test signing cancellation")
}
