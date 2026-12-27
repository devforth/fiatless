package historybackfill_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type testHistoryPageWriter struct {
	write func(context.Context, *gorm.DB, historybackfill.Job, historybackfill.Page) error
}

func (w *testHistoryPageWriter) WriteHistoryPage(
	ctx context.Context,
	tx *gorm.DB,
	job historybackfill.Job,
	page historybackfill.Page,
) error {
	if w.write == nil {
		return nil
	}
	return w.write(ctx, tx, job, page)
}

func historyKey(fixture testutil.CanonicalIngestFixture, stream string) historybackfill.AdapterKey {
	return historybackfill.AdapterKey{
		BlockchainID: fixture.BlockchainID, Provider: "etherscan_v2", Stream: stream,
	}
}

func newHistoryStore(t *testing.T, fixture testutil.CanonicalIngestFixture, writer *testHistoryPageWriter) *historybackfill.SQLStore {
	t.Helper()
	store, err := historybackfill.NewSQLStore(fixture.DB, writer)
	if err != nil {
		t.Fatalf("construct history SQL store: %v", err)
	}
	return store
}

func TestHistorySQLStoreExactClaimAtomicPageAndFairYield(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewCanonicalIngestFixture(t)
	wantedID := fixture.InsertHistoryJob(t, "evm_txlist")
	unsupportedID := fixture.InsertHistoryJob(t, "unsupported_stream")
	if err := fixture.DB.Exec(`
		CREATE TABLE history_page_test_records (
			job_id UUID NOT NULL,
			cursor JSONB NOT NULL,
			payload TEXT NOT NULL
		)
	`).Error; err != nil {
		t.Fatal(err)
	}

	writer := &testHistoryPageWriter{write: func(_ context.Context, tx *gorm.DB, job historybackfill.Job, page historybackfill.Page) error {
		payload, ok := page.Payload.(string)
		if !ok {
			return fmt.Errorf("unexpected payload %T", page.Payload)
		}
		return tx.Exec(`
			INSERT INTO history_page_test_records (job_id, cursor, payload)
			VALUES (?, ?::jsonb, ?)
		`, job.ID, string(page.OpaqueCursor), payload).Error
	}}
	store := newHistoryStore(t, fixture, writer)
	job, err := store.Claim(context.Background(), "history-replica-a", []historybackfill.AdapterKey{
		historyKey(fixture, "evm_txlist"),
	}, time.Minute)
	if err != nil {
		t.Fatalf("claim exact history stream: %v", err)
	}
	var boundary struct {
		Position int64 `json:"position"`
	}
	if err := json.Unmarshal(job.FrozenUpperBoundary, &boundary); err != nil {
		t.Fatalf("decode claimed boundary: %v", err)
	}
	if job.ID != wantedID || job.DepositWalletID != fixture.WalletID ||
		job.WalletID != fixture.WalletID || job.DeliveryCount != 1 || boundary.Position != 100 {
		t.Fatalf("claimed history job = %#v", job)
	}
	page := historybackfill.Page{
		OpaqueCursor: []byte(`{"page":1}`), Payload: "canonical-page-one",
	}
	if err := store.CommitPage(context.Background(), *job, page); err != nil {
		t.Fatalf("commit history page: %v", err)
	}
	job.OpaqueCursor = page.OpaqueCursor
	job.AttemptCount = 0
	if err := store.Yield(context.Background(), *job); err != nil {
		t.Fatalf("yield history page: %v", err)
	}

	var persisted models.HistoryBackfillJob
	if err := fixture.DB.First(&persisted, "id = ?", wantedID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.HistoryBackfillJobStatusPending || persisted.AttemptCount != 0 ||
		persisted.DeliveryCount != 1 || persisted.LeaseOwner != nil ||
		string(persisted.OpaqueCursor) != `{"page": 1}` && string(persisted.OpaqueCursor) != `{"page":1}` {
		t.Fatalf("yielded history row = %#v cursor=%s", persisted, persisted.OpaqueCursor)
	}
	var markerCount int64
	if err := fixture.DB.Table("history_page_test_records").Where("job_id = ?", wantedID).Count(&markerCount).Error; err != nil {
		t.Fatal(err)
	}
	if markerCount != 1 {
		t.Fatalf("canonical page marker count = %d, want 1", markerCount)
	}
	var unsupported models.HistoryBackfillJob
	if err := fixture.DB.First(&unsupported, "id = ?", unsupportedID).Error; err != nil {
		t.Fatal(err)
	}
	if unsupported.Status != models.HistoryBackfillJobStatusPending || unsupported.DeliveryCount != 0 {
		t.Fatalf("unsupported history row was claimed: %#v", unsupported)
	}

	var deposit models.DepositWallet
	if err := fixture.DB.First(&deposit, "id = ?", fixture.WalletID).Error; err != nil {
		t.Fatal(err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusRunning {
		t.Fatalf("deposit history status = %q, want running", deposit.HistorySyncStatus)
	}
}

func TestHistorySQLStoreRollsBackPayloadWhenCursorCannotCommit(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewCanonicalIngestFixture(t)
	fixture.InsertHistoryJob(t, "evm_txlist")
	if err := fixture.DB.Exec(`CREATE TABLE history_page_rollback_records (job_id UUID PRIMARY KEY)`).Error; err != nil {
		t.Fatal(err)
	}
	writer := &testHistoryPageWriter{write: func(_ context.Context, tx *gorm.DB, job historybackfill.Job, _ historybackfill.Page) error {
		if err := tx.Exec(`INSERT INTO history_page_rollback_records (job_id) VALUES (?)`, job.ID).Error; err != nil {
			return err
		}
		return errors.New("simulated canonical writer failure")
	}}
	store := newHistoryStore(t, fixture, writer)
	job, err := store.Claim(context.Background(), "history-rollback", []historybackfill.AdapterKey{
		historyKey(fixture, "evm_txlist"),
	}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	err = store.CommitPage(context.Background(), *job, historybackfill.Page{
		OpaqueCursor: []byte(`{"page":1}`), Payload: "will-rollback",
	})
	if err == nil || !strings.Contains(err.Error(), "simulated canonical writer failure") {
		t.Fatalf("commit error = %v", err)
	}
	var markerCount int64
	if err := fixture.DB.Table("history_page_rollback_records").Count(&markerCount).Error; err != nil {
		t.Fatal(err)
	}
	if markerCount != 0 {
		t.Fatalf("writer row escaped failed cursor transaction: %d", markerCount)
	}
	var persisted models.HistoryBackfillJob
	if err := fixture.DB.First(&persisted, "id = ?", job.ID).Error; err != nil {
		t.Fatal(err)
	}
	if string(persisted.OpaqueCursor) != `{}` || persisted.Status != models.HistoryBackfillJobStatusRunning {
		t.Fatalf("failed page advanced durable state: %#v cursor=%s", persisted, persisted.OpaqueCursor)
	}
}

func TestHistorySQLStoreAggregatesCompletionAcrossStreams(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewCanonicalIngestFixture(t)
	firstID := fixture.InsertHistoryJob(t, "evm_txlist")
	secondID := fixture.InsertHistoryJob(t, "evm_txlistinternal")
	store := newHistoryStore(t, fixture, &testHistoryPageWriter{})

	complete := func(stream string, expectedID uuid.UUID) {
		t.Helper()
		job, err := store.Claim(context.Background(), "history-completer-"+stream,
			[]historybackfill.AdapterKey{historyKey(fixture, stream)}, time.Minute)
		if err != nil {
			t.Fatalf("claim %s: %v", stream, err)
		}
		if job.ID != expectedID {
			t.Fatalf("claimed %s job %s, want %s", stream, job.ID, expectedID)
		}
		page := historybackfill.Page{OpaqueCursor: []byte(`{"done":true}`), Done: true}
		if err := store.CommitPage(context.Background(), *job, page); err != nil {
			t.Fatalf("commit %s final page: %v", stream, err)
		}
		if err := store.Complete(context.Background(), *job); err != nil {
			t.Fatalf("complete %s: %v", stream, err)
		}
	}

	complete("evm_txlist", firstID)
	var afterFirst models.DepositWallet
	if err := fixture.DB.First(&afterFirst, "id = ?", fixture.WalletID).Error; err != nil {
		t.Fatal(err)
	}
	if afterFirst.HistorySyncStatus != models.DepositHistorySyncStatusRunning ||
		afterFirst.HistorySyncCompletedAt != nil {
		t.Fatalf("wallet completed before every stream: %#v", afterFirst)
	}

	complete("evm_txlistinternal", secondID)
	var completed models.DepositWallet
	if err := fixture.DB.First(&completed, "id = ?", fixture.WalletID).Error; err != nil {
		t.Fatal(err)
	}
	if completed.HistorySyncStatus != models.DepositHistorySyncStatusCompleted ||
		completed.HistorySyncCompletedAt == nil {
		t.Fatalf("completed wallet history = %#v", completed)
	}
	var events int64
	if err := fixture.DB.Model(&models.OutboxEvent{}).Where("aggregate_id = ?", fixture.WalletID.String()).
		Count(&events).Error; err != nil {
		t.Fatal(err)
	}
	if events != 0 {
		t.Fatalf("a completed history sent the merchant %d event(s), want none", events)
	}
}

func TestHistorySQLStoreFencesLeaseAndRedactsTerminalFailure(t *testing.T) {
	t.Parallel()
	fixture := testutil.NewCanonicalIngestFixture(t)
	fixture.InsertHistoryJob(t, "evm_txlist")
	store := newHistoryStore(t, fixture, &testHistoryPageWriter{})
	job, err := store.Claim(context.Background(), "history-owner", []historybackfill.AdapterKey{
		historyKey(fixture, "evm_txlist"),
	}, time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	stale := *job
	stale.LeaseOwner = "other-owner"
	if err := store.CommitPage(context.Background(), stale, historybackfill.Page{
		OpaqueCursor: []byte(`{"page":1}`),
	}); !errors.Is(err, historybackfill.ErrLeaseLost) {
		t.Fatalf("stale owner commit error = %v, want ErrLeaseLost", err)
	}

	failure := historybackfill.SafeError{
		Code: "provider_account_disabled", PublicMessage: "History provider is unavailable for this network.",
		Retryable: false, Cause: errors.New("secret provider response api-key=do-not-store"),
		Diagnostic: "the provider answered HTTP 403",
	}
	if err := store.Fail(context.Background(), *job, failure); err != nil {
		t.Fatalf("fail leased history job: %v", err)
	}
	var persisted models.HistoryBackfillJob
	if err := fixture.DB.First(&persisted, "id = ?", job.ID).Error; err != nil {
		t.Fatal(err)
	}
	if persisted.Status != models.HistoryBackfillJobStatusFailed || persisted.AttemptCount != 1 ||
		persisted.LastError == nil || strings.Contains(*persisted.LastError, "api-key") {
		t.Fatalf("terminal history job leaked private failure: %#v", persisted)
	}
	var deposit models.DepositWallet
	if err := fixture.DB.First(&deposit, "id = ?", fixture.WalletID).Error; err != nil {
		t.Fatal(err)
	}
	if deposit.HistorySyncStatus != models.DepositHistorySyncStatusFailed ||
		deposit.HistorySyncFailureCode == nil || *deposit.HistorySyncFailureCode != failure.Code ||
		deposit.HistorySyncFailureMessage == nil || *deposit.HistorySyncFailureMessage !=
		"History provider is unavailable for this network: the provider answered HTTP 403" {
		t.Fatalf("safe deposit history failure = %#v", deposit)
	}
}
