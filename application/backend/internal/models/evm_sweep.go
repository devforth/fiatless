package models

import (
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

type EVMSweepSessionStatus string

const (
	EVMSweepSessionStatusQueued    EVMSweepSessionStatus = "queued"
	EVMSweepSessionStatusPlanning  EVMSweepSessionStatus = "planning"
	EVMSweepSessionStatusPlanned   EVMSweepSessionStatus = "planned"
	EVMSweepSessionStatusFailed    EVMSweepSessionStatus = "failed"
	EVMSweepSessionStatusCancelled EVMSweepSessionStatus = "cancelled"
)

type EVMSweepSession struct {
	ID                uuid.UUID             `gorm:"type:uuid;primaryKey"`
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
	// Closes enrolment so a fresh session can see new wallets; Status stays 'planned'.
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
	// Written when the leg's hold is consumed, freeing the address lane; terminal.
	EVMSweepItemStatusSettled   EVMSweepItemStatus = "settled"
	EVMSweepItemStatusSkipped   EVMSweepItemStatus = "skipped"
	EVMSweepItemStatusCancelled EVMSweepItemStatus = "cancelled"
)

type EVMSweepItem struct {
	ID              uuid.UUID          `gorm:"type:uuid;primaryKey"`
	SessionID       uuid.UUID          `gorm:"type:uuid;not null"`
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
