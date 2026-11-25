package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"

	"gorm.io/gorm"
)

const (
	historyRollbackConflictEventKey = "private:event:key:api-token=do-not-log"
	historyRollbackConflictReason   = "private deterministic conflict reason"
)

var errHistoryRollbackEvidenceDatabase = errors.New("private rollback evidence database failure")

type historyRollbackEvidenceFailureWriter struct {
	db               *gorm.DB
	handlerCalls     int
	rollbackObserved bool
}

func (w *historyRollbackEvidenceFailureWriter) WriteHistoryPage(
	_ context.Context,
	tx *gorm.DB,
	job historybackfill.Job,
	_ historybackfill.Page,
) error {
	if err := tx.Exec(`
		INSERT INTO history_rollback_evidence_payload (job_id) VALUES (?)
	`, job.ID).Error; err != nil {
		return err
	}
	return &canonical.ContentConflictError{
		BlockchainID: job.BlockchainID,
		EventKey:     historyRollbackConflictEventKey,
		Reason:       historyRollbackConflictReason,
		Provider:     job.Provider,
	}
}

func (w *historyRollbackEvidenceFailureWriter) HandleHistoryPageRollback(
	ctx context.Context,
	job historybackfill.Job,
	_ historybackfill.Page,
	cause error,
) error {
	if !errors.Is(cause, canonical.ErrContentConflict) {
		return nil
	}
	w.handlerCalls++

	var payloadCount int64
	if err := w.db.WithContext(ctx).Table("history_rollback_evidence_payload").
		Where("job_id = ?", job.ID).Count(&payloadCount).Error; err != nil {
		return err
	}
	var persisted models.HistoryBackfillJob
	if err := w.db.WithContext(ctx).First(&persisted, "id = ?", job.ID).Error; err != nil {
		return err
	}
	w.rollbackObserved = payloadCount == 0 && string(persisted.OpaqueCursor) == `{}`

	dbErr := w.db.WithContext(ctx).Exec(`
		INSERT INTO history_rollback_evidence_failure (job_id, evidence)
		VALUES (?, 'rejected')
	`, job.ID).Error
	if dbErr == nil {
		return errors.New("rollback evidence fixture unexpectedly accepted invalid evidence")
	}
	return fmt.Errorf("%w: %v", errHistoryRollbackEvidenceDatabase, dbErr)
}

type historyRollbackEvidenceFailureAdapter struct {
	key   historybackfill.AdapterKey
	calls int
}

func (a *historyRollbackEvidenceFailureAdapter) Key() historybackfill.AdapterKey {
	return a.key
}

func (a *historyRollbackEvidenceFailureAdapter) FetchPage(
	_ context.Context,
	_ historybackfill.Job,
) (historybackfill.Page, error) {
	a.calls++
	return historybackfill.Page{
		OpaqueCursor: []byte(`{"page":1}`),
		Payload:      "canonical-conflict",
	}, nil
}

func prepareHistoryRollbackEvidenceFailureStore(
	t *testing.T,
	fixture canonicalIngestFixture,
) (*historybackfill.SQLStore, *historyRollbackEvidenceFailureWriter) {
	t.Helper()
	if err := fixture.db.Exec(`
		CREATE TABLE history_rollback_evidence_payload (
			job_id UUID PRIMARY KEY
		)
	`).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Exec(`
		CREATE TABLE history_rollback_evidence_failure (
			job_id UUID PRIMARY KEY,
			evidence TEXT NOT NULL CHECK (evidence = 'accepted')
		)
	`).Error; err != nil {
		t.Fatal(err)
	}
	writer := &historyRollbackEvidenceFailureWriter{db: fixture.db}
	store, err := historybackfill.NewSQLStore(fixture.db, writer)
	if err != nil {
		t.Fatalf("construct history rollback-evidence store: %v", err)
	}
	return store, writer
}

func assertHistoryRollbackEvidenceAtomicity(
	t *testing.T,
	fixture canonicalIngestFixture,
	jobID any,
	writer *historyRollbackEvidenceFailureWriter,
) {
	t.Helper()
	if writer.handlerCalls != 1 || !writer.rollbackObserved {
		t.Fatalf("post-rollback handler calls=%d rollbackObserved=%t", writer.handlerCalls, writer.rollbackObserved)
	}
	var payloadCount int64
	if err := fixture.db.Table("history_rollback_evidence_payload").
		Where("job_id = ?", jobID).Count(&payloadCount).Error; err != nil {
		t.Fatal(err)
	}
	if payloadCount != 0 {
		t.Fatalf("history payload escaped failed page transaction: %d", payloadCount)
	}
	var evidenceCount int64
	if err := fixture.db.Table("history_rollback_evidence_failure").
		Where("job_id = ?", jobID).Count(&evidenceCount).Error; err != nil {
		t.Fatal(err)
	}
	if evidenceCount != 0 {
		t.Fatalf("invalid rollback evidence unexpectedly persisted: %d", evidenceCount)
	}
	var pageEvents int64
	if err := fixture.db.Model(&models.OutboxEvent{}).
		Where("aggregate_id = ? AND event_type = 'wallet.history_sync.page_committed'", fixture.walletID.String()).
		Count(&pageEvents).Error; err != nil {
		t.Fatal(err)
	}
	if pageEvents != 0 {
		t.Fatalf("page-committed event escaped failed page transaction: %d", pageEvents)
	}
}

func TestHistoryCommitPagePreservesBothRollbackEvidenceFailureCauses(t *testing.T) {
	t.Parallel()
	fixture := newCanonicalIngestFixture(t)
	fixture.insertHistoryJob(t, "evm_txlist", true)
	store, writer := prepareHistoryRollbackEvidenceFailureStore(t, fixture)
	job, err := store.Claim(context.Background(), "history-evidence-fence", []historybackfill.AdapterKey{
		historyKey(fixture, "evm_txlist"),
	}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}

	err = store.CommitPage(context.Background(), *job, historybackfill.Page{
		OpaqueCursor: []byte(`{"page":1}`),
		Payload:      "canonical-conflict",
	})
	const boundedError = "history page rollback evidence could not be persisted"
	if err == nil || err.Error() != boundedError {
		t.Fatalf("commit error = %q, want bounded %q", err, boundedError)
	}
	if !errors.Is(err, canonical.ErrContentConflict) {
		t.Fatalf("commit error lost canonical conflict cause: %v", err)
	}
	if !errors.Is(err, errHistoryRollbackEvidenceDatabase) {
		t.Fatalf("commit error lost rollback evidence database cause: %v", err)
	}
	var conflict *canonical.ContentConflictError
	if !errors.As(err, &conflict) || conflict.EventKey != historyRollbackConflictEventKey {
		t.Fatalf("commit error lost typed deterministic conflict: %#v", conflict)
	}
	for _, privateText := range []string{
		historyRollbackConflictEventKey,
		historyRollbackConflictReason,
		errHistoryRollbackEvidenceDatabase.Error(),
		"history_rollback_evidence_failure_evidence_check",
	} {
		if strings.Contains(err.Error(), privateText) {
			t.Fatalf("bounded commit error disclosed private text %q: %q", privateText, err)
		}
	}

	assertHistoryRollbackEvidenceAtomicity(t, fixture, job.ID, writer)
	var persisted models.HistoryBackfillJob
	if err := fixture.db.First(&persisted, "id = ?", job.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.HistoryBackfillJobStatusRunning || persisted.AttemptCount != 0 ||
		persisted.LeaseOwner == nil || string(persisted.OpaqueCursor) != `{}` || persisted.LastError != nil {
		t.Fatalf("failed page mutated durable job state: %#v cursor=%s", persisted, persisted.OpaqueCursor)
	}
}

func TestHistoryWorkerRetriesWhenRollbackEvidenceCannotPersist(t *testing.T) {
	t.Parallel()
	fixture := newCanonicalIngestFixture(t)
	jobID := fixture.insertHistoryJob(t, "evm_txlist", true)
	store, writer := prepareHistoryRollbackEvidenceFailureStore(t, fixture)
	adapter := &historyRollbackEvidenceFailureAdapter{key: historyKey(fixture, "evm_txlist")}
	registry, err := historybackfill.NewRegistry(adapter)
	if err != nil {
		t.Fatal(err)
	}
	config := historybackfill.DefaultConfig()
	config.WorkerID = "history-rollback-evidence-worker"
	worker, err := historybackfill.NewWorker(store, registry, config)
	if err != nil {
		t.Fatal(err)
	}

	handled, runErr := worker.RunOnce(context.Background())
	const retryError = "history backfill retry scheduled with code history_page_rollback_evidence_failed"
	if !handled || runErr == nil || runErr.Error() != retryError {
		t.Fatalf("worker result handled=%t error=%q, want bounded retry", handled, runErr)
	}
	if adapter.calls != 1 {
		t.Fatalf("adapter fetch calls = %d, want 1", adapter.calls)
	}
	for _, privateText := range []string{
		historyRollbackConflictEventKey,
		historyRollbackConflictReason,
		errHistoryRollbackEvidenceDatabase.Error(),
	} {
		if strings.Contains(runErr.Error(), privateText) {
			t.Fatalf("worker retry error disclosed private text %q: %q", privateText, runErr)
		}
	}

	assertHistoryRollbackEvidenceAtomicity(t, fixture, jobID, writer)
	var persisted models.HistoryBackfillJob
	if err := fixture.db.First(&persisted, "id = ?", jobID).Error; err != nil {
		t.Fatal(err)
	}
	const safeLastError = "history backfill failed with code history_page_rollback_evidence_failed"
	if persisted.Status != models.HistoryBackfillJobStatusRetry || persisted.AttemptCount != 1 ||
		persisted.DeliveryCount != 1 || persisted.NextAttemptAt == nil || persisted.LeaseOwner != nil ||
		persisted.LeaseAcquiredAt != nil || persisted.LeaseExpiresAt != nil ||
		string(persisted.OpaqueCursor) != `{}` || persisted.LastError == nil || *persisted.LastError != safeLastError {
		t.Fatalf("retried history job = %#v cursor=%s", persisted, persisted.OpaqueCursor)
	}
	var deposit models.DepositWallet
	if err := fixture.db.First(&deposit, "id = ?", fixture.walletID).Error; err != nil {
		t.Fatal(err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusRunning ||
		deposit.HistorySyncFailureCode != nil || deposit.HistorySyncFailureMessage != nil {
		t.Fatalf("retry terminally failed deposit history: %#v", deposit)
	}
	var retryEvents int64
	if err := fixture.db.Model(&models.OutboxEvent{}).
		Where("aggregate_id = ? AND event_type = 'wallet.history_sync.retry_scheduled'", fixture.walletID.String()).
		Count(&retryEvents).Error; err != nil {
		t.Fatal(err)
	}
	if retryEvents != 1 {
		t.Fatalf("history retry outbox events = %d, want 1", retryEvents)
	}
	var failureEvents int64
	if err := fixture.db.Model(&models.OutboxEvent{}).
		Where("aggregate_id = ? AND event_type = 'wallet.history_sync.failed'", fixture.walletID.String()).
		Count(&failureEvents).Error; err != nil {
		t.Fatal(err)
	}
	if failureEvents != 0 {
		t.Fatalf("history failure outbox events = %d, want 0", failureEvents)
	}
}
