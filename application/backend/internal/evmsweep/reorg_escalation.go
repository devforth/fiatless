package evmsweep

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// reappearanceTimedOutReason is the safe operator vocabulary for a sweep whose
// orphaned transaction never returned.
const reappearanceTimedOutReason = "reappearance_timed_out"

var (
	ErrInvalidReorgEscalation = errors.New("invalid EVM sweep reorg escalation")

	// ErrReorgEscalationConflict means another replica moved the same case
	// first. The caller retries on its next cycle.
	ErrReorgEscalationConflict = errors.New("EVM sweep reorg case changed concurrently")
)

type staleReorgCase struct {
	CaseID      uuid.UUID `gorm:"column:id"`
	ExecutionID uuid.UUID `gorm:"column:evm_sweep_leg_execution_id"`
	ProjectID   uuid.UUID `gorm:"column:project_id"`
	Generation  int64     `gorm:"column:generation"`
	TxHash      string    `gorm:"column:tx_hash"`
}

// ParkStaleReorgCases escalates open canonical reorg cases whose transaction has
// not reappeared within olderThan, and returns how many it moved.
//
// This exists because freezing is only half a safety property. Freezing the
// swept accounts is correct while the transaction's fate is unknown, but a fate
// that stays unknown forever would leave a project's balance permanently
// unspendable with nothing raised. Escalation converts silence into an alert;
// it deliberately does not thaw anything, because the value's whereabouts are
// still unproven — only a human can decide what happened.
// networkIDs scopes it to the runtimes the caller actually operates. Without
// that scope an EVM worker parks a Tron lane's cases (both families share this
// table) and the audit trail names the wrong worker for a chain it does not run.
func ParkStaleReorgCases(
	ctx context.Context,
	db *gorm.DB,
	workerID string,
	networkIDs []uuid.UUID,
	olderThan time.Duration,
	limit int,
) (int, error) {
	allowed, networkErr := normalizeExecutionNetworks(networkIDs)
	if db == nil || ctx == nil || olderThan <= 0 || limit <= 0 ||
		networkErr != nil || strings.TrimSpace(workerID) == "" || len(workerID) > 255 {
		return 0, ErrInvalidReorgEscalation
	}

	var candidates []staleReorgCase
	if err := db.WithContext(ctx).Raw(`
		SELECT id, evm_sweep_leg_execution_id, project_id, generation, tx_hash
		  FROM evm_sweep_canonical_reorg_cases
		 WHERE status = 'open'
		   AND blockchain_id IN ?
		   AND detected_at <= clock_timestamp() - CAST(? AS INTERVAL)
		 ORDER BY detected_at, id
		 LIMIT ?
	`, allowed, intervalLiteral(olderThan), limit).Scan(&candidates).Error; err != nil {
		return 0, fmt.Errorf("load stale EVM sweep reorg cases: %w", err)
	}

	parked := 0
	for _, candidate := range candidates {
		// One transaction per case: a failure to escalate one must not roll back
		// the escalations that already succeeded.
		err := db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
			return parkStaleReorgCase(tx, workerID, candidate)
		})
		if errors.Is(err, ErrReorgEscalationConflict) {
			continue
		}
		if err != nil {
			return parked, err
		}
		parked++
	}
	return parked, nil
}

func parkStaleReorgCase(tx *gorm.DB, workerID string, candidate staleReorgCase) error {
	var locked struct {
		Status string `gorm:"column:status"`
	}
	if err := tx.Raw(`
		SELECT status FROM evm_sweep_canonical_reorg_cases
		 WHERE id = ? FOR UPDATE
	`, candidate.CaseID).Scan(&locked).Error; err != nil {
		return fmt.Errorf("lock stale EVM sweep reorg case: %w", err)
	}
	if locked.Status != string(models.EVMSweepCanonicalReorgStatusOpen) {
		return ErrReorgEscalationConflict
	}

	var now time.Time
	if err := tx.Raw("SELECT clock_timestamp()").Scan(&now).Error; err != nil {
		return fmt.Errorf("read database time: %w", err)
	}

	caseUpdate := tx.Table("evm_sweep_canonical_reorg_cases").
		Where("id = ? AND status = 'open'", candidate.CaseID).
		Updates(map[string]any{
			"status":                models.EVMSweepCanonicalReorgStatusOperatorAttention,
			"operator_attention_at": now,
			"attention_reason_code": reappearanceTimedOutReason,
			"updated_at":            now,
		})
	if caseUpdate.Error != nil {
		return fmt.Errorf("park stale EVM sweep reorg case: %w", caseUpdate.Error)
	}
	if caseUpdate.RowsAffected != 1 {
		return ErrReorgEscalationConflict
	}

	executionUpdate := tx.Table("evm_sweep_leg_executions").
		Where("id = ? AND status = 'reorg_pending'", candidate.ExecutionID).
		Updates(map[string]any{
			"status":                 "operator_attention",
			"attention_reason_code":  reappearanceTimedOutReason,
			"attention_requested_at": now,
			"updated_at":             now,
		})
	if executionUpdate.Error != nil {
		return fmt.Errorf("park stale EVM sweep execution: %w", executionUpdate.Error)
	}
	if executionUpdate.RowsAffected != 1 {
		return ErrReorgEscalationConflict
	}

	return appendStaleReorgEscalationEvent(tx, workerID, candidate, now)
}

func appendStaleReorgEscalationEvent(
	tx *gorm.DB,
	workerID string,
	candidate staleReorgCase,
	now time.Time,
) error {
	metadata, _ := json.Marshal(map[string]any{
		"case_id": candidate.CaseID.String(), "generation": candidate.Generation,
		"tx_hash": candidate.TxHash, "reason_code": reappearanceTimedOutReason,
	})
	projectID := candidate.ProjectID
	audit := models.AuditEvent{
		ID: uuid.New(), ProjectID: &projectID, ActorType: models.AuditActorTypeWorker,
		ActorID: workerID, Action: "sweep.canonical_reorg_timed_out",
		TargetType: "evm_sweep_leg_execution", TargetID: candidate.ExecutionID.String(),
		Metadata: datatypes.JSON(metadata), OccurredAt: now, CreatedAt: now,
	}
	if err := tx.Omit(clause.Associations).Create(&audit).Error; err != nil {
		return fmt.Errorf("append stale EVM sweep reorg audit: %w", err)
	}

	payload, err := json.Marshal(map[string]any{
		"case_id":               candidate.CaseID.String(),
		"execution_id":          candidate.ExecutionID.String(),
		"generation":            candidate.Generation,
		"status":                "operator_attention",
		"tx_hash":               candidate.TxHash,
		"attention_reason_code": reappearanceTimedOutReason,
	})
	if err != nil {
		return fmt.Errorf("encode stale EVM sweep reorg event: %w", err)
	}
	event := models.OutboxEvent{
		ID: uuid.New(), ProjectID: &projectID,
		DeduplicationKey: fmt.Sprintf(
			"sweep-reorg:%s:sweep.reorg_operator_attention", candidate.CaseID),
		EventType: "sweep.reorg_operator_attention", AggregateType: "evm_sweep_leg_execution",
		AggregateID: candidate.ExecutionID.String(), SchemaVersion: 1,
		Payload: datatypes.JSON(payload), OccurredAt: now, AvailableAt: now, CreatedAt: now,
	}
	if err := tx.Clauses(clause.OnConflict{DoNothing: true}).
		Omit(clause.Associations).Create(&event).Error; err != nil {
		return fmt.Errorf("append stale EVM sweep reorg event: %w", err)
	}
	return nil
}

// intervalLiteral renders a duration as a Postgres interval used through a
// parameterised cast. Microsecond resolution matches the column's precision and
// keeps short windows expressible, which tests rely on and production does not.
func intervalLiteral(duration time.Duration) string {
	microseconds := int64(duration / time.Microsecond)
	if microseconds < 1 {
		microseconds = 1
	}
	return fmt.Sprintf("%d microseconds", microseconds)
}
