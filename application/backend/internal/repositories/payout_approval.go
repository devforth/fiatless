package repositories

import (
	"context"
	"fmt"
	"strings"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

// A coin's fresh USD price on the create's transaction, nil without one; the composition root passes
// rates.FreshUSDPrices, as this package may not import rates.
type USDPrice func(ctx context.Context, tx *gorm.DB, coinCode string) (*decimal.Decimal, error)

// One lock for the whole install, held to the create's commit: two payouts under Auto never pass a limit together.
const PayoutApprovalLock = `SELECT pg_advisory_xact_lock(hashtextextended('fiatless:payout-approval', 0))`

// What the install's payouts that went out with no approval hold now, this one's not counted: a merchant's payouts
// alone, never a sweep or a gas top-up. now() is the create's own start, a bound idx_withdrawals_payouts_without_approval
// ranges over; the UTC day lies inside the last 24 hours.
const payoutLimitWindowSQL = `
	SELECT COALESCE(sum(payout.usd_value) FILTER (WHERE payout.destination_address = ?), 0) AS destination_24h_usd,
	       COALESCE(sum(payout.usd_value) FILTER (WHERE payout.created_at > now() - interval '1 hour'), 0)
	           AS install_hour_usd,
	       COALESCE(sum(payout.usd_value) FILTER (WHERE payout.created_at >= date_trunc('day', now(), 'UTC')), 0)
	           AS install_day_usd,
	       count(*) FILTER (WHERE payout.created_at > now() - interval '1 hour') AS install_hour_payouts,
	       count(*) FILTER (WHERE payout.created_at >= date_trunc('day', now(), 'UTC')) AS install_day_payouts
	  FROM withdrawals AS payout
	 WHERE payout.kind = 'payout' AND payout.approval_reason IS NULL
	   AND payout.created_at > now() - interval '24 hours'`

type payoutApproval struct {
	status   models.WithdrawalStatus
	reason   *string
	usdValue *decimal.Decimal
}

// How the install starts a payout: queued, or held as needs_approval with the first limit it passes. Nothing refuses it.
func decidePayoutApproval(
	ctx context.Context, tx *gorm.DB, price USDPrice, coinCode, destination string, amount ledger.ExactAmount,
) (payoutApproval, error) {
	var settings models.PayoutApprovalSettings
	if err := tx.Take(&settings).Error; err != nil {
		return payoutApproval{}, fmt.Errorf("read the payout approval settings: %w", err)
	}
	usd, err := payoutUSDValue(ctx, tx, price, coinCode, amount)
	if err != nil {
		return payoutApproval{}, err
	}
	approval := payoutApproval{status: models.WithdrawalStatusQueued, usdValue: usd}
	hold := func(reason string) (payoutApproval, error) {
		approval.status, approval.reason = models.WithdrawalStatusNeedsApproval, &reason
		return approval, nil
	}
	switch {
	case settings.Mode == models.PayoutApprovalOff:
		return approval, nil
	case settings.Mode != models.PayoutApprovalAuto:
		return hold("every payout needs an operator's approval")
	case usd == nil:
		return hold("no fresh USD rate for " + coinCode)
	}
	if err := tx.Exec(PayoutApprovalLock).Error; err != nil {
		return payoutApproval{}, fmt.Errorf("serialize the payout limits: %w", err)
	}
	var held struct {
		Destination24hUSD  decimal.Decimal `gorm:"column:destination_24h_usd"`
		InstallHourUSD     decimal.Decimal `gorm:"column:install_hour_usd"`
		InstallDayUSD      decimal.Decimal `gorm:"column:install_day_usd"`
		InstallHourPayouts int64           `gorm:"column:install_hour_payouts"`
		InstallDayPayouts  int64           `gorm:"column:install_day_payouts"`
	}
	if err := tx.Raw(payoutLimitWindowSQL, destination).Scan(&held).Error; err != nil {
		return payoutApproval{}, fmt.Errorf("read what the payout limits hold: %w", err)
	}
	for _, limit := range []struct {
		over bool
		text string
	}{
		{held.Destination24hUSD.Add(*usd).GreaterThan(settings.Destination24hUSD), fmt.Sprintf(
			"over the %s USD limit for one destination (%s USD to it in 24 hours)",
			usdText(settings.Destination24hUSD), usdText(held.Destination24hUSD.Add(*usd)))},
		{held.InstallHourUSD.Add(*usd).GreaterThan(settings.InstallHourUSD), fmt.Sprintf(
			"over the %s USD hourly limit (%s USD in the last hour)",
			usdText(settings.InstallHourUSD), usdText(held.InstallHourUSD.Add(*usd)))},
		{held.InstallDayUSD.Add(*usd).GreaterThan(settings.InstallDayUSD), fmt.Sprintf(
			"over the %s USD daily limit (%s USD today, UTC)",
			usdText(settings.InstallDayUSD), usdText(held.InstallDayUSD.Add(*usd)))},
		{held.InstallHourPayouts+1 > settings.InstallHourPayouts, fmt.Sprintf(
			"over the %d payouts hourly limit (%d in the last hour)", settings.InstallHourPayouts,
			held.InstallHourPayouts+1)},
		{held.InstallDayPayouts+1 > settings.InstallDayPayouts, fmt.Sprintf(
			"over the %d payouts daily limit (%d today, UTC)", settings.InstallDayPayouts, held.InstallDayPayouts+1)},
	} {
		if limit.over {
			return hold(limit.text)
		}
	}
	return approval, nil
}

// The payout's USD value at its coin's fresh rate, to the cent; nil with none, as a confirmation keeps none.
func payoutUSDValue(
	ctx context.Context, tx *gorm.DB, price USDPrice, coinCode string, amount ledger.ExactAmount,
) (*decimal.Decimal, error) {
	if price == nil {
		return nil, nil
	}
	rate, err := price(ctx, tx, coinCode)
	if err != nil || rate == nil {
		return nil, err
	}
	units, err := decimal.NewFromString(amount.String())
	if err != nil {
		return nil, fmt.Errorf("read the payout's amount: %w", err)
	}
	value := units.Mul(*rate).Round(2)
	return &value, nil
}

// 10350.5 reads 10,350.50 and 10000 reads 10,000.
func usdText(value decimal.Decimal) string {
	whole, cents, _ := strings.Cut(value.StringFixed(2), ".")
	sign := ""
	if strings.HasPrefix(whole, "-") {
		sign, whole = "-", whole[1:]
	}
	for i := len(whole) - 3; i > 0; i -= 3 {
		whole = whole[:i] + "," + whole[i:]
	}
	if cents == "00" {
		return sign + whole
	}
	return sign + whole + "." + cents
}
