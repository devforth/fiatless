package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// Sweep models begin with migration 18 planning evidence. Later migrations add
// inert pre-sign reservation state without granting nonce, signing, or send
// authority.

type EVMSweepSessionStatus string

const (
	EVMSweepSessionStatusQueued    EVMSweepSessionStatus = "queued"
	EVMSweepSessionStatusPlanning  EVMSweepSessionStatus = "planning"
	EVMSweepSessionStatusPlanned   EVMSweepSessionStatus = "planned"
	EVMSweepSessionStatusFailed    EVMSweepSessionStatus = "failed"
	EVMSweepSessionStatusCancelled EVMSweepSessionStatus = "cancelled"
)

func (s EVMSweepSessionStatus) Valid() bool {
	switch s {
	case EVMSweepSessionStatusQueued, EVMSweepSessionStatusPlanning,
		EVMSweepSessionStatusPlanned, EVMSweepSessionStatusFailed,
		EVMSweepSessionStatusCancelled:
		return true
	}
	return false
}

func (s EVMSweepSessionStatus) Terminal() bool {
	return s == EVMSweepSessionStatusFailed || s == EVMSweepSessionStatusCancelled
}

type EVMSweepSession struct {
	ID                uuid.UUID             `gorm:"type:uuid;primaryKey"`
	ProjectID         uuid.UUID             `gorm:"type:uuid;not null"`
	BlockchainID      uuid.UUID             `gorm:"type:uuid;not null"`
	ChainAssetID      uuid.UUID             `gorm:"type:uuid;not null"`
	RequestToken      uuid.UUID             `gorm:"type:uuid;not null"`
	AllowlistRevision int64                 `gorm:"not null"`
	SweepPolicyDigest string                `gorm:"not null"`
	TreasuryAddress   string                `gorm:"not null"`
	PlanningCutoffAt  time.Time             `gorm:"not null"`
	PlanningCursor    *uuid.UUID            `gorm:"type:uuid"`
	Status            EVMSweepSessionStatus `gorm:"type:varchar(32);not null;default:queued"`
	LeaseOwner        *string
	LeaseAcquiredAt   *time.Time
	LeaseExpiresAt    *time.Time
	LeaseFencingToken int64 `gorm:"not null;default:0"`
	AttemptCount      int   `gorm:"not null;default:0"`
	MaxAttempts       int   `gorm:"not null;default:20"`
	LastAttemptAt     *time.Time
	FailureCode       *string
	CancelledBy       *string
	CancelReasonCode  *string
	CancelledAt       *time.Time
	// CompletedAt closes the session's enrolment window: its items are all out
	// of 'queued' and no fee hold is active, so the asset is free for a fresh
	// session that can see wallets created since. Status stays 'planned' —
	// migration 61 explains why the completion is a timestamp and not a status.
	CompletedAt *time.Time
	CreatedBy   string         `gorm:"not null"`
	Metadata    datatypes.JSON `gorm:"type:jsonb;not null;default:'{}'"`
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

func (EVMSweepSession) TableName() string { return "evm_sweep_sessions" }

type EVMSweepItemStatus string

const (
	EVMSweepItemStatusQueued   EVMSweepItemStatus = "queued"
	EVMSweepItemStatusReserved EVMSweepItemStatus = "reserved"
	// Settled is what makes sweeping repeatable: migration 71 writes it when a
	// leg's hold is consumed, which is what frees the address lane for the next
	// round. It is terminal and the trigger makes it immutable.
	EVMSweepItemStatusSettled   EVMSweepItemStatus = "settled"
	EVMSweepItemStatusSkipped   EVMSweepItemStatus = "skipped"
	EVMSweepItemStatusCancelled EVMSweepItemStatus = "cancelled"
)

func (s EVMSweepItemStatus) Valid() bool {
	switch s {
	case EVMSweepItemStatusQueued, EVMSweepItemStatusReserved,
		EVMSweepItemStatusSettled, EVMSweepItemStatusSkipped,
		EVMSweepItemStatusCancelled:
		return true
	}
	return false
}

func (s EVMSweepItemStatus) Terminal() bool {
	return s == EVMSweepItemStatusSettled ||
		s == EVMSweepItemStatusSkipped || s == EVMSweepItemStatusCancelled
}

type EVMSweepItem struct {
	ID              uuid.UUID          `gorm:"type:uuid;primaryKey"`
	SessionID       uuid.UUID          `gorm:"type:uuid;not null"`
	ProjectID       uuid.UUID          `gorm:"type:uuid;not null"`
	BlockchainID    uuid.UUID          `gorm:"type:uuid;not null"`
	ChainAssetID    uuid.UUID          `gorm:"type:uuid;not null"`
	DepositWalletID uuid.UUID          `gorm:"type:uuid;not null"`
	SourceAddress   string             `gorm:"not null"`
	DerivationPath  string             `gorm:"not null"`
	Status          EVMSweepItemStatus `gorm:"type:varchar(32);not null;default:queued"`
	SkipReasonCode  *string
	Metadata        datatypes.JSON `gorm:"type:jsonb;not null;default:'{}'"`
	CreatedAt       time.Time
	UpdatedAt       time.Time
}

func (EVMSweepItem) TableName() string { return "evm_sweep_items" }
