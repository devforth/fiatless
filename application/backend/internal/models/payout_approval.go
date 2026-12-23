package models

import (
	"time"

	"github.com/shopspring/decimal"
)

// A payout the install's approval held: no lane claims it until an operator approves or rejects it.
const WithdrawalStatusNeedsApproval WithdrawalStatus = "needs_approval"

// How the install starts a payout: Off queues every one, Auto holds one over a limit (a new address's among them) or
// with no fresh USD rate (USDT and USDC count as 1 USD), Manual holds every one.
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
	// What the payouts to addresses new to the install may total over 24 hours, and how old an address's first
	// confirmed payout is before it is known.
	NewDestinations24hUSD decimal.Decimal `gorm:"column:new_destinations_24h_usd"`
	KnownAfterDays        int64           `gorm:"column:known_after_days"`
	ChangedBy             *string         `gorm:"column:changed_by"`
	ChangedAt             *time.Time      `gorm:"column:changed_at"`
}

func (PayoutApprovalSettings) TableName() string { return "payout_approval_settings" }
