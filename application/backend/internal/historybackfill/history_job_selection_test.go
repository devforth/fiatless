package historybackfill_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

func TestHistoryBackfillOpaqueCursorAndSkipLockedSelection(t *testing.T) {
	t.Parallel()
	fixture := newHistoryActivationFixture(t)
	addExistingWalletERC20Asset(t, fixture)

	// Two streams, so two of the wallet's jobs are ready at once.
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(historybackfill.EnrollmentPlan{
		BlockchainID: fixture.blockchainID, CheckpointStream: "live:evm:canonical:v1",
		CheckpointMaxAge: time.Minute, MaxAttempts: 4,
		Streams: []historybackfill.StreamPlan{
			{Provider: "test_history", Stream: "native_history",
				AssetStandards: []models.AssetStandard{models.AssetStandardNative}},
			{Provider: "test_history", Stream: "token_history",
				AssetStandards: []models.AssetStandard{models.AssetStandardEVMERC20}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := enqueuer.EnqueueExistingWallets(
		context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 1,
	); err != nil {
		t.Fatalf("enroll pre-cutover wallet: %v", err)
	}

	var jobs []models.HistoryBackfillJob
	if err := fixture.db.Where("deposit_wallet_id = ?", fixture.walletID).
		Order("stream").Find(&jobs).Error; err != nil {
		t.Fatal(err)
	}
	if len(jobs) != 2 || jobs[0].Stream != "native_history" || jobs[1].Stream != "token_history" {
		t.Fatalf("canonical history jobs = %#v", jobs)
	}
	for _, job := range jobs {
		if job.DepositWalletID == nil {
			t.Fatalf("expected the deposit wallet's job, got %#v", job)
		}
	}
	early, late := jobs[0], jobs[1] // native_history scheduled first, token_history next

	now := time.Now().UTC()
	cursor := datatypes.JSON([]byte(`{"continuation":{"provider":"opaque","parts":["A",17,{"marker":null}]}}`))
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", early.ID).
		Updates(map[string]any{
			"opaque_cursor":   cursor,
			"status":          models.HistoryBackfillJobStatusPending,
			"attempt_count":   1,
			"next_attempt_at": now.Add(-2 * time.Minute),
		}).Error; err != nil {
		t.Fatalf("advance early job cursor/schedule: %v", err)
	}
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", late.ID).
		Update("next_attempt_at", now.Add(-time.Minute)).Error; err != nil {
		t.Fatalf("schedule late job: %v", err)
	}

	var cursorPreserved bool
	if err := fixture.db.Raw(
		"SELECT opaque_cursor = CAST(? AS jsonb) FROM history_backfill_jobs WHERE id = ?",
		string(cursor), early.ID,
	).Scan(&cursorPreserved).Error; err != nil {
		t.Fatalf("compare opaque cursor: %v", err)
	}
	if !cursorPreserved {
		t.Fatal("nested provider cursor did not round-trip as the same JSONB value")
	}

	const selectReady = `
		SELECT id
		FROM history_backfill_jobs
		WHERE status = 'pending'
		  AND next_attempt_at <= ?
		ORDER BY next_attempt_at, created_at, id
		FOR UPDATE SKIP LOCKED
		LIMIT 1`
	type selectedJob struct{ ID uuid.UUID }

	tx1 := fixture.db.Begin()
	if tx1.Error != nil {
		t.Fatalf("begin first leasing transaction: %v", tx1.Error)
	}
	defer tx1.Rollback()
	var first selectedJob
	if err := tx1.Raw(selectReady, now).Scan(&first).Error; err != nil {
		t.Fatalf("select first ready history job: %v", err)
	}
	if first.ID != early.ID {
		t.Fatalf("first leased history job = %s, want %s", first.ID, early.ID)
	}

	tx2 := fixture.db.Begin()
	if tx2.Error != nil {
		t.Fatalf("begin second leasing transaction: %v", tx2.Error)
	}
	defer tx2.Rollback()
	var second selectedJob
	if err := tx2.Raw(selectReady, now).Scan(&second).Error; err != nil {
		t.Fatalf("select second ready history job with SKIP LOCKED: %v", err)
	}
	if second.ID != late.ID {
		t.Fatalf("second leased history job = %s, want unlocked job %s", second.ID, late.ID)
	}
	if err := tx2.Rollback().Error; err != nil {
		t.Fatalf("rollback second leasing transaction: %v", err)
	}
	if err := tx1.Rollback().Error; err != nil {
		t.Fatalf("rollback first leasing transaction: %v", err)
	}

	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", late.ID).
		Update("next_attempt_at", now.Add(time.Hour)).Error; err != nil {
		t.Fatalf("defer late job: %v", err)
	}
	var readyCount int64
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).
		Where("status IN ('pending','retry') AND next_attempt_at <= ?", now).
		Count(&readyCount).Error; err != nil {
		t.Fatalf("count ready jobs: %v", err)
	}
	if readyCount != 1 {
		t.Fatalf("ready canonical jobs = %d, want only the past-due job", readyCount)
	}

	var indexDefinition string
	if err := fixture.db.Raw(`
		SELECT indexdef
		FROM pg_indexes
		WHERE schemaname = current_schema() AND indexname = 'idx_history_backfill_jobs_ready'
	`).Scan(&indexDefinition).Error; err != nil {
		t.Fatalf("inspect history ready index: %v", err)
	}
	if !strings.Contains(indexDefinition, "next_attempt_at, created_at, id") ||
		!strings.Contains(indexDefinition, "status") {
		t.Fatalf("history ready index is not canonical selection-shaped: %s", indexDefinition)
	}

	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", early.ID).
		Update("frozen_upper_boundary", datatypes.JSON([]byte(`{"position":999,"block_hash":"rewrite"}`))).Error; err == nil ||
		!strings.Contains(err.Error(), "frozen") {
		t.Fatalf("boundary mutation error = %v, want frozen trigger error", err)
	}

	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", early.ID).Updates(map[string]any{
		"status":       models.HistoryBackfillJobStatusCompleted,
		"completed_at": time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("complete history job: %v", err)
	}
	if err := fixture.db.Model(&models.HistoryBackfillJob{}).Where("id = ?", early.ID).
		Update("opaque_cursor", datatypes.JSON([]byte(`{"unexpected":"rewrite"}`))).Error; err == nil ||
		!strings.Contains(err.Error(), "terminal") {
		t.Fatalf("terminal cursor mutation error = %v, want terminal trigger error", err)
	}
}
