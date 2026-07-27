package evmsweep

import (
	"errors"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrPlanningEvidenceExpired = errors.New("EVM sweep planning evidence expired")

type planningFreshness struct {
	databaseNow       time.Time
	referencePosition int64
	policy            AssetPolicy
}

type latestPlanObservation struct {
	PlanGeneration    int64     `gorm:"column:plan_generation"`
	ObservationID     uuid.UUID `gorm:"column:observation_id"`
	BlockID           uuid.UUID `gorm:"column:block_id"`
	BlockPosition     int64     `gorm:"column:block_position"`
	CheckpointVersion int64     `gorm:"column:checkpoint_version"`
}

func nextPlanGenerationForObservation(
	latest latestPlanObservation,
	candidateID uuid.UUID,
	candidateBlockID uuid.UUID,
	candidatePosition int64,
	candidateCheckpointVersion int64,
) (int64, bool) {
	const maximumPlanGeneration = int64(^uint64(0) >> 1)
	if latest.PlanGeneration == 0 {
		return 1, candidateID != uuid.Nil && candidateBlockID != uuid.Nil &&
			candidatePosition >= 0 && candidateCheckpointVersion > 0
	}
	if latest.PlanGeneration < 0 || latest.PlanGeneration == maximumPlanGeneration ||
		latest.ObservationID == uuid.Nil || latest.BlockID == uuid.Nil ||
		latest.BlockPosition < 0 || latest.CheckpointVersion <= 0 ||
		candidateID == uuid.Nil || candidateID == latest.ObservationID ||
		candidateBlockID == uuid.Nil || candidatePosition < latest.BlockPosition ||
		candidateCheckpointVersion <= latest.CheckpointVersion ||
		(candidatePosition == latest.BlockPosition && candidateBlockID == latest.BlockID) {
		return 0, false
	}
	return latest.PlanGeneration + 1, true
}

func loadPlanningDatabaseTime(tx *gorm.DB) (time.Time, error) {
	var row struct {
		DatabaseNow time.Time `gorm:"column:database_now"`
	}
	result := tx.Raw(`SELECT clock_timestamp() AS database_now`).Scan(&row)
	if result.Error != nil {
		return time.Time{}, fmt.Errorf("read EVM sweep planning database time: %w", result.Error)
	}
	if result.RowsAffected != 1 || row.DatabaseNow.IsZero() {
		return time.Time{}, errors.New("invalid EVM sweep planning database time")
	}
	return row.DatabaseNow, nil
}

func validatePlanningObservationFreshness(
	freshness planningFreshness,
	observedAt time.Time,
	observedPosition int64,
) error {
	if freshness.databaseNow.IsZero() || observedAt.IsZero() ||
		observedAt.After(freshness.databaseNow) || observedPosition < 0 ||
		freshness.referencePosition < observedPosition ||
		freshness.policy.ObservationMaxAge <= 0 ||
		freshness.policy.ReferenceMaxBlockGap < 0 {
		return errors.New("invalid EVM sweep planning freshness evidence")
	}
	if freshness.databaseNow.Sub(observedAt) > freshness.policy.ObservationMaxAge ||
		freshness.referencePosition-observedPosition > freshness.policy.ReferenceMaxBlockGap {
		return ErrPlanningEvidenceExpired
	}
	return nil
}

func validatePlanningQuoteFreshness(
	freshness planningFreshness,
	quoteStartedAt *time.Time,
	plannedAt time.Time,
) error {
	if freshness.databaseNow.IsZero() || quoteStartedAt == nil || quoteStartedAt.IsZero() ||
		plannedAt.IsZero() || quoteStartedAt.After(plannedAt) ||
		plannedAt.After(freshness.databaseNow) ||
		freshness.policy.ProviderQuoteMaxAge <= 0 {
		return errors.New("invalid EVM sweep fee-quote freshness evidence")
	}
	if freshness.databaseNow.Sub(*quoteStartedAt) > freshness.policy.ProviderQuoteMaxAge {
		return ErrPlanningEvidenceExpired
	}
	return nil
}

func validatePendingQuoteFreshness(
	freshness planningFreshness,
	quoteStartedAt time.Time,
) error {
	if freshness.databaseNow.IsZero() || quoteStartedAt.IsZero() ||
		quoteStartedAt.After(freshness.databaseNow) ||
		freshness.policy.ProviderQuoteMaxAge <= 0 {
		return errors.New("invalid EVM sweep fee-quote freshness evidence")
	}
	if freshness.databaseNow.Sub(quoteStartedAt) > freshness.policy.ProviderQuoteMaxAge {
		return ErrPlanningEvidenceExpired
	}
	return nil
}

func samePlanningEvidenceTimes(
	leftQuoteStartedAt, rightQuoteStartedAt *time.Time,
	leftPlannedAt, rightPlannedAt time.Time,
) bool {
	if !leftPlannedAt.Equal(rightPlannedAt) ||
		(leftQuoteStartedAt == nil) != (rightQuoteStartedAt == nil) {
		return false
	}
	return leftQuoteStartedAt == nil || leftQuoteStartedAt.Equal(*rightQuoteStartedAt)
}
