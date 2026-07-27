package repositories_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/historybackfill"
	"fiatless/internal/models"

	"gorm.io/gorm"
)

var errRecognizedHistoryConflict = errors.New("recognized canonical history conflict")

type historyRollbackHandlerWriter struct {
	db               *gorm.DB
	fail             bool
	handlerCalls     int
	rollbackObserved bool
}

func (w *historyRollbackHandlerWriter) WriteHistoryPage(
	_ context.Context,
	tx *gorm.DB,
	job historybackfill.Job,
	_ historybackfill.Page,
) error {
	if err := tx.Exec(`INSERT INTO history_page_hook_payload (job_id) VALUES (?)`, job.ID).Error; err != nil {
		return err
	}
	if w.fail {
		return errRecognizedHistoryConflict
	}
	return nil
}

func (w *historyRollbackHandlerWriter) HandleHistoryPageRollback(
	ctx context.Context,
	job historybackfill.Job,
	_ historybackfill.Page,
	cause error,
) error {
	if !errors.Is(cause, errRecognizedHistoryConflict) {
		return nil
	}
	w.handlerCalls++
	var payloadCount int64
	if err := w.db.WithContext(ctx).Table("history_page_hook_payload").
		Where("job_id = ?", job.ID).Count(&payloadCount).Error; err != nil {
		return err
	}
	var persisted models.HistoryBackfillJob
	if err := w.db.WithContext(ctx).First(&persisted, "id = ?", job.ID).Error; err != nil {
		return err
	}
	w.rollbackObserved = payloadCount == 0 && string(persisted.OpaqueCursor) == `{}`
	return w.db.WithContext(ctx).Exec(`
		INSERT INTO history_page_hook_conflicts (job_id) VALUES (?)
		ON CONFLICT (job_id) DO NOTHING
	`, job.ID).Error
}

func TestHistoryCommitPageRunsRecognizedHookOnlyAfterRollback(t *testing.T) {
	fixture := newCanonicalIngestFixture(t)
	fixture.insertHistoryJob(t, "evm_txlist", true)
	if err := fixture.db.Exec(`CREATE TABLE history_page_hook_payload (job_id UUID PRIMARY KEY)`).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.db.Exec(`CREATE TABLE history_page_hook_conflicts (job_id UUID PRIMARY KEY)`).Error; err != nil {
		t.Fatal(err)
	}
	writer := &historyRollbackHandlerWriter{db: fixture.db, fail: true}
	store, err := historybackfill.NewSQLStore(fixture.db, writer)
	if err != nil {
		t.Fatal(err)
	}
	job, err := store.Claim(context.Background(), "history-hook", []historybackfill.AdapterKey{
		historyKey(fixture, "evm_txlist"),
	}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	page := historybackfill.Page{OpaqueCursor: []byte(`{"page":1}`), Payload: "canonical-conflict"}
	err = store.CommitPage(context.Background(), *job, page)
	if !errors.Is(err, errRecognizedHistoryConflict) {
		t.Fatalf("recognized conflict error = %v", err)
	}
	if writer.handlerCalls != 1 || !writer.rollbackObserved {
		t.Fatalf("post-rollback hook calls=%d rollbackObserved=%t", writer.handlerCalls, writer.rollbackObserved)
	}
	var conflictCount int64
	if err := fixture.db.Table("history_page_hook_conflicts").Where("job_id = ?", job.ID).
		Count(&conflictCount).Error; err != nil {
		t.Fatal(err)
	}
	if conflictCount != 1 {
		t.Fatalf("durable post-rollback conflict count = %d", conflictCount)
	}

	// A subsequent successful commit uses the same writer but must not invoke
	// the rollback hook; legacy PageWriter implementations remain unaffected by
	// the optional interface assertion.
	writer.fail = false
	if err := store.CommitPage(context.Background(), *job, page); err != nil {
		t.Fatalf("commit after recognized rollback: %v", err)
	}
	if writer.handlerCalls != 1 {
		t.Fatalf("rollback hook ran after successful commit: %d", writer.handlerCalls)
	}
	var persisted models.HistoryBackfillJob
	if err := fixture.db.First(&persisted, "id = ?", job.ID).Error; err != nil {
		t.Fatal(err)
	}
	if string(persisted.OpaqueCursor) != `{"page": 1}` && string(persisted.OpaqueCursor) != `{"page":1}` {
		t.Fatalf("successful cursor = %s", persisted.OpaqueCursor)
	}
}
