package models

import (
	"time"

	"github.com/shopspring/decimal"
)

// A payout the install's approval held: no lane claims it until an operator approves or rejects it.
const WithdrawalStatusNeedsApproval WithdrawalStatus = "needs_approval"

// How the install starts a payout: Off queues every one, Auto holds one over a limit or with no fresh USD rate,
// Manual holds every one.
type PayoutApprovalMode string

const (
	PayoutApprovalOff    PayoutApprovalMode = "off"
	PayoutApprovalAuto   PayoutApprovalMode = "auto"
	PayoutApprovalManual PayoutApprovalMode = "manual"
)

func (m PayoutApprovalMode) Valid() bool {
	return m == PayoutApprovalOff || m == PayoutApprovalAuto || m == PayoutApprovalManual
}

// payout_approval_settings' one row; ChangedBy is nil while the shipped limits stand.
type PayoutApprovalSettings struct {
	Mode               PayoutApprovalMode `gorm:"column:mode"`
	Destination24hUSD  decimal.Decimal    `gorm:"column:destination_24h_usd"`
	InstallHourUSD     decimal.Decimal    `gorm:"column:install_hour_usd"`
	InstallDayUSD      decimal.Decimal    `gorm:"column:install_day_usd"`
	InstallHourPayouts int64              `gorm:"column:install_hour_payouts"`
	InstallDayPayouts  int64              `gorm:"column:install_day_payouts"`
	ChangedBy          *string            `gorm:"column:changed_by"`
	ChangedAt          *time.Time         `gorm:"column:changed_at"`
}

func (PayoutApprovalSettings) TableName() string { return "payout_approval_settings" }
