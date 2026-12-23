package repositories

import (
	"context"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"

	"github.com/devforth/fiatless/application/backend/internal/assets"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
)

// A coin's fresh USD price on the create's transaction, nil without one; the composition root passes
// rates.FreshUSDPrices, as this package may not import rates.
type USDPrice func(ctx context.Context, tx *gorm.DB, coinCode string) (*decimal.Decimal, error)

type networkToken struct {
	network uuid.UUID
	key     assets.AssetKey
}

// The tokens the limits count as 1 USD: the real USDT and USDC, by network and contract, never by coin code, as an
// operator may list any contract as usdt. An EVM network added by settings is not on the list: its tokens use the
// market price or wait for a person until a line is added.
var oneUSDTokens = func() map[networkToken]bool {
	spl := func(mint string) (assets.CanonicalAsset, error) {
		return assets.NewSolanaFungible(string(assets.SolanaOriginalTokenProgram), mint)
	}
	tokens := map[networkToken]bool{}
	for _, token := range []struct {
		network  string
		asset    func(contract string) (assets.CanonicalAsset, error)
		contract string
	}{
		{chainids.TronMainnetBlockchainID, assets.NewTronTRC20, "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"},            // USDT
		{chainids.TronNileBlockchainID, assets.NewTronTRC20, "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"},               // USDT
		{chainids.EthereumMainnetBlockchainID, assets.NewEVMERC20, "0xdac17f958d2ee523a2206206994597c13d831ec7"}, // USDT
		{chainids.EthereumMainnetBlockchainID, assets.NewEVMERC20, "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"}, // USDC
		{chainids.EthereumSepoliaBlockchainID, assets.NewEVMERC20, "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238"}, // USDC
		{chainids.BSCMainnetBlockchainID, assets.NewEVMERC20, "0x55d398326f99059ff775485246999027b3197955"},      // Binance-Peg USDT
		{chainids.BSCMainnetBlockchainID, assets.NewEVMERC20, "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d"},      // Binance-Peg USDC
		{chainids.SolanaMainnetBlockchainID, spl, "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"},                // USDT
		{chainids.SolanaMainnetBlockchainID, spl, "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"},                // USDC
		{chainids.SolanaDevnetBlockchainID, spl, "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"},                 // USDC
	} {
		asset, err := token.asset(token.contract)
		if err != nil {
			panic(fmt.Sprintf("the token %s that counts as 1 USD: %v", token.contract, err))
		}
		tokens[networkToken{uuid.MustParse(token.network), asset.Key()}] = true
	}
	return tokens
}()

func oneUSD(context.Context, *gorm.DB, string) (*decimal.Decimal, error) {
	one := decimal.NewFromInt(1)
	return &one, nil
}

// One lock for the whole install, held to the create's commit: two payouts under Auto never pass a limit together.
const PayoutApprovalLock = `SELECT pg_advisory_xact_lock(hashtextextended('fiatless:payout-approval', 0))`

// What the install's payouts that went out with no approval hold now, this one's not counted, and whether the install
// knows this destination: the database's own answers, which its approval guard (validate_payout_approval) reads again
// at the insert.
const payoutLimitWindowSQL = `
	SELECT held.*, public.payout_destination_known(@network, @destination, @tag) AS destination_known
	  FROM public.payout_limit_window(@destination) AS held`

// A price may move by this much below its recent prices before Auto stops trusting it: a stablecoin never comes close,
// and a falling price is the only way a payout is undervalued (a rising one holds sooner).
const priceDropBound = 25

// Whether the coin's price sources were set in the last 24 hours, and the highest USD rate the install valued the
// coin's payouts at in them: payouts worth a dollar or more, so the cents a value is rounded to move it 0.5% at most.
const payoutPriceGuardSQL = `
	SELECT EXISTS (SELECT 1 FROM audit_events AS change
	                WHERE change.target_type = 'coin' AND change.target_id = @code
	                  AND change.action IN ('coin.create', 'coin.rate_sources')
	                  AND change.occurred_at > now() - interval '24 hours') AS sources_changed,
	       (SELECT max(payout.usd_value / payout.amount)
	          FROM withdrawals AS payout
	          JOIN chain_assets AS asset ON asset.id = payout.chain_asset_id
	          JOIN coins AS coin ON coin.id = asset.coin_id
	         WHERE coin.code = @code AND payout.kind = 'payout' AND payout.usd_value >= 1
	           AND payout.created_at > now() - interval '24 hours') AS highest_rate`

type payoutApproval struct {
	status   models.WithdrawalStatus
	reason   *string
	usdValue *decimal.Decimal
}

// How the install starts a payout: queued, or held as needs_approval with the first limit it passes. Nothing refuses it.
func decidePayoutApproval(
	ctx context.Context, tx *gorm.DB, price USDPrice, coinCode string, token networkToken, destination string,
	tag *int64, amount ledger.ExactAmount,
) (payoutApproval, error) {
	var settings models.PayoutApprovalSettings
	// Shared to the commit: the approval guard reads the same settings at the insert.
	if err := tx.Clauses(clause.Locking{Strength: "SHARE"}).Take(&settings).Error; err != nil {
		return payoutApproval{}, fmt.Errorf("read the payout approval settings: %w", err)
	}
	countsAsOneUSD := oneUSDTokens[token]
	if countsAsOneUSD {
		price = oneUSD
	}
	rate, usd, err := payoutUSDValue(ctx, tx, price, coinCode, amount)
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
	if !countsAsOneUSD {
		// A price source decides what the limits count, so a new one, or a price far below its recent ones, waits for a
		// person.
		var guard struct {
			SourcesChanged bool             `gorm:"column:sources_changed"`
			HighestRate    *decimal.Decimal `gorm:"column:highest_rate"`
		}
		if err := tx.Raw(payoutPriceGuardSQL, map[string]any{"code": coinCode}).Scan(&guard).Error; err != nil {
			return payoutApproval{}, fmt.Errorf("read the recent prices of %s: %w", coinCode, err)
		}
		switch {
		case guard.SourcesChanged:
			return hold("the price sources of " + coinCode + " changed in the last 24 hours")
		case guard.HighestRate != nil && rate.Mul(decimal.NewFromInt(100)).LessThan(
			guard.HighestRate.Mul(decimal.NewFromInt(100-priceDropBound))):
			return hold(fmt.Sprintf("the %s USD rate %s is more than %d%% below %s, its highest in 24 hours", coinCode,
				rate.String(), priceDropBound, guard.HighestRate.Round(8).String()))
		}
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
		NewDestinationsUSD decimal.Decimal `gorm:"column:new_destinations_24h_usd"`
		DestinationKnown   bool            `gorm:"column:destination_known"`
	}
	if err := tx.Raw(payoutLimitWindowSQL, map[string]any{"network": token.network, "destination": destination, "tag": tag}).
		Scan(&held).Error; err != nil {
		return payoutApproval{}, fmt.Errorf("read what the payout limits hold: %w", err)
	}
	for _, limit := range []struct {
		over bool
		text string
	}{
		{held.Destination24hUSD.Add(*usd).GreaterThan(settings.Destination24hUSD), fmt.Sprintf(
			"over the %s USD limit for one destination (%s USD to it in 24 hours)",
			usdText(settings.Destination24hUSD), usdText(held.Destination24hUSD.Add(*usd)))},
		// A few small payouts cannot make an address known: only a person's approval, or days after one confirmed.
		{!held.DestinationKnown && held.NewDestinationsUSD.Add(*usd).GreaterThan(settings.NewDestinations24hUSD),
			fmt.Sprintf("new address, over the %s USD limit for new addresses (%s USD to them in 24 hours)",
				usdText(settings.NewDestinations24hUSD), usdText(held.NewDestinationsUSD.Add(*usd)))},
		{held.InstallHourUSD.Add(*usd).GreaterThan(settings.InstallHourUSD), fmt.Sprintf(
			"over the %s USD hourly limit (%s USD in the last hour)",
			usdText(settings.InstallHourUSD), usdText(held.InstallHourUSD.Add(*usd)))},
		{held.InstallDayUSD.Add(*usd).GreaterThan(settings.InstallDayUSD), fmt.Sprintf(
			"over the %s USD limit for 24 hours (%s USD in the last 24 hours)",
			usdText(settings.InstallDayUSD), usdText(held.InstallDayUSD.Add(*usd)))},
		{held.InstallHourPayouts+1 > settings.InstallHourPayouts, fmt.Sprintf(
			"over the %d payouts hourly limit (%d in the last hour)", settings.InstallHourPayouts,
			held.InstallHourPayouts+1)},
		{held.InstallDayPayouts+1 > settings.InstallDayPayouts, fmt.Sprintf(
			"over the %d payouts limit for 24 hours (%d in the last 24 hours)", settings.InstallDayPayouts,
			held.InstallDayPayouts+1)},
	} {
		if limit.over {
			return hold(limit.text)
		}
	}
	return approval, nil
}

// The coin's fresh rate and the payout's USD value at it, to the cent; nil with none, as a confirmation keeps none.
func payoutUSDValue(
	ctx context.Context, tx *gorm.DB, price USDPrice, coinCode string, amount ledger.ExactAmount,
) (*decimal.Decimal, *decimal.Decimal, error) {
	if price == nil {
		return nil, nil, nil
	}
	rate, err := price(ctx, tx, coinCode)
	if err != nil || rate == nil {
		return nil, nil, err
	}
	units, err := decimal.NewFromString(amount.String())
	if err != nil {
		return nil, nil, fmt.Errorf("read the payout's amount: %w", err)
	}
	value := units.Mul(*rate).Round(2)
	return rate, &value, nil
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
