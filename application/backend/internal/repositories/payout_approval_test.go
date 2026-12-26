package repositories_test

import (
	"context"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/ops"
	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

const (
	approvalDestination = "0x1111111111111111111111111111111111111111"
	approvalOther       = "0x2222222222222222222222222222222222222222"
)

// The kind fixture's network sweeps (a bound treasury, a deposit wallet); payouts go out on a Sepolia asset of six
// decimals, priced at 1 USD by two fresh sources. The limits are the install's, whatever the network.
type approvalFixture struct {
	testutil.KindFixture
	asset, payoutNetwork uuid.UUID
	store                *repositories.SQLExternalAPIStore
}

func seedApprovalFixture(t *testing.T) approvalFixture {
	t.Helper()
	f := approvalFixture{KindFixture: testutil.SeedKindFixture(t)}
	paid := testutil.SeedExternalAssetFixture(t, f.DB, "ethereum", new(6), ledger.AmountModelAtomicInteger)
	f.asset, f.payoutNetwork = paid.AssetID, paid.NetworkID
	f.store = repositoriestest.NewExternalStore(t, f.DB, paid.NetworkID).PriceWith(rates.FreshUSDPrices(rates.DefaultPolicy()))
	priceAsset(t, f.DB, f.asset, "1")
	return f
}

// Two fresh sources price the asset's coin at price USD, as the collector leaves them.
func priceAsset(t *testing.T, db *gorm.DB, assetID uuid.UUID, price string) {
	t.Helper()
	for _, provider := range []string{"kraken", "bitstamp"} {
		testutil.MustExec(t, db, `
			INSERT INTO market_rate_provider_polls (provider, fence, next_poll_at, last_attempt_at)
			VALUES (?, 1, now() + interval '1 minute', now()) ON CONFLICT (provider) DO NOTHING`, provider)
		testutil.MustExec(t, db, `
			UPDATE coins SET rate_sources = COALESCE(rate_sources, '{}') || jsonb_build_object(?::text, ? || id::text)
			 WHERE id = (SELECT coin_id FROM chain_assets WHERE id = ?)`, provider, provider, assetID)
		testutil.MustExec(t, db, `
			INSERT INTO market_rate_observations (coin_id, provider, instrument, price, source_updated_at, received_at)
			SELECT asset.coin_id, ?, ? || asset.coin_id::text, ?::numeric, now() - interval '5 seconds',
			       now() - interval '5 seconds'
			  FROM chain_assets AS asset WHERE asset.id = ?
			ON CONFLICT (coin_id, provider) DO UPDATE
			   SET price = EXCLUDED.price, source_updated_at = EXCLUDED.source_updated_at,
			       received_at = EXCLUDED.received_at`, provider, provider, price, assetID)
	}
}

// The limits a test names, and a new-address budget no test of another limit reaches (setNewAddressBudget sets one).
func setPayoutApproval(t *testing.T, db *gorm.DB, mode, destination, hour, day string, hourly, daily int) {
	t.Helper()
	testutil.MustExec(t, db, `
		UPDATE payout_approval_settings
		   SET mode = ?, destination_24h_usd = ?::numeric, install_hour_usd = ?::numeric, install_day_usd = ?::numeric,
		       install_hour_payouts = ?, install_day_payouts = ?, new_destinations_24h_usd = 1000000000`,
		mode, destination, hour, day, hourly, daily)
}

func setNewAddressBudget(t *testing.T, db *gorm.DB, usd string) {
	t.Helper()
	testutil.MustExec(t, db, `UPDATE payout_approval_settings SET new_destinations_24h_usd = ?::numeric`, usd)
}

type approvalOutcome struct {
	Status         string  `gorm:"column:status"`
	ApprovalReason *string `gorm:"column:approval_reason"`
	USDValue       *string `gorm:"column:usd_value"`
	NextAttemptAt  *time.Time
}

func (f approvalFixture) pay(t *testing.T, amount, destination string) approvalOutcome {
	t.Helper()
	stored, err := f.store.CreateQueuedWithdrawal(context.Background(), repositories.CreateWithdrawalParams{
		ExternalID: testutil.NewExternalID(), AssetID: f.asset,
		Amount: testutil.MustParseExactAmount(amount), DestinationAddress: destination,
		FeePolicy: "normal", RequestedBy: "approval-test",
	})
	if err != nil {
		t.Fatalf("create a payout of %s: %v", amount, err)
	}
	var outcome approvalOutcome
	if err := f.DB.Raw(`SELECT status, approval_reason, usd_value::text AS usd_value, next_attempt_at
	                      FROM withdrawals WHERE id = ?`, stored.ResourceID).Scan(&outcome).Error; err != nil {
		t.Fatal(err)
	}
	// The 202 says what the row says.
	if !strings.Contains(string(stored.Body), `"status":"`+outcome.Status+`"`) {
		t.Fatalf("the 202 %s does not say status %s", stored.Body, outcome.Status)
	}
	return outcome
}

func (o approvalOutcome) want(t *testing.T, what, status, reason string) {
	t.Helper()
	got := ""
	if o.ApprovalReason != nil {
		got = *o.ApprovalReason
	}
	if o.Status != status || got != reason {
		t.Fatalf("%s: %s %q, want %s %q", what, o.Status, got, status, reason)
	}
	if (o.Status == "queued") == (o.NextAttemptAt == nil) {
		t.Fatalf("%s: a %s payout's next attempt is %v", what, o.Status, o.NextAttemptAt)
	}
}

// Auto holds the payout that would pass a limit and names that limit; the one at the limit goes. Nothing is refused.
func TestAutoHoldsThePayoutThatWouldPassALimitAndNamesIt(t *testing.T) {
	t.Parallel()
	const wide = "1000000"
	t.Run("one destination over 24 hours", func(t *testing.T) {
		t.Parallel()
		f := seedApprovalFixture(t)
		setPayoutApproval(t, f.DB, "auto", "5000", wide, wide, 1000, 1000)
		f.pay(t, "4000", approvalDestination).want(t, "the first", "queued", "")
		f.pay(t, "1000", approvalDestination).want(t, "the one at the limit", "queued", "")
		f.pay(t, "0.01", approvalDestination).want(t, "a cent over", "needs_approval",
			"over the 5,000 USD limit for one destination (5,000.01 USD to it in 24 hours)")
		f.pay(t, "4000", approvalOther).want(t, "another destination", "queued", "")
	})
	t.Run("the install's hour", func(t *testing.T) {
		t.Parallel()
		f := seedApprovalFixture(t)
		setPayoutApproval(t, f.DB, "auto", wide, "10000", wide, 1000, 1000)
		f.pay(t, "10000.01", approvalDestination).want(t, "one payout over", "needs_approval",
			"over the 10,000 USD hourly limit (10,000.01 USD in the last hour)")
		// A held payout counts nothing: only the payouts that went out without approval do.
		f.pay(t, "10000", approvalDestination).want(t, "the limit itself", "queued", "")
		f.pay(t, "0.01", approvalOther).want(t, "a cent more", "needs_approval",
			"over the 10,000 USD hourly limit (10,000.01 USD in the last hour)")
	})
	// A second before today's 00:00 UTC is inside the last 24 hours, so midnight opens no second day; a payout of 24
	// hours and a minute ago counts nothing.
	t.Run("the install's 24 hours, across midnight", func(t *testing.T) {
		t.Parallel()
		f := seedApprovalFixture(t)
		f.insertPast(t, "20000", `date_trunc('day', clock_timestamp(), 'UTC') - interval '1 second'`)
		f.insertPast(t, "20000", `clock_timestamp() - interval '24 hours 1 minute'`)
		setPayoutApproval(t, f.DB, "auto", wide, wide, "25000", 1000, 1000)
		f.pay(t, "5000", approvalDestination).want(t, "the rest of the 24 hours' limit", "queued", "")
		f.pay(t, "0.01", approvalDestination).want(t, "a cent over", "needs_approval",
			"over the 25,000 USD limit for 24 hours (25,000.01 USD in the last 24 hours)")
	})
	t.Run("payouts in the install's hour", func(t *testing.T) {
		t.Parallel()
		f := seedApprovalFixture(t)
		setPayoutApproval(t, f.DB, "auto", wide, wide, wide, 2, 1000)
		f.pay(t, "1", approvalDestination).want(t, "the first", "queued", "")
		f.pay(t, "1", approvalDestination).want(t, "the second", "queued", "")
		f.pay(t, "1", approvalDestination).want(t, "the third", "needs_approval",
			"over the 2 payouts hourly limit (3 in the last hour)")
	})
	t.Run("payouts in the install's 24 hours, across midnight", func(t *testing.T) {
		t.Parallel()
		f := seedApprovalFixture(t)
		f.insertPast(t, "1", `date_trunc('day', clock_timestamp(), 'UTC') - interval '1 second'`)
		f.insertPast(t, "1", `clock_timestamp() - interval '24 hours 1 minute'`)
		setPayoutApproval(t, f.DB, "auto", wide, wide, wide, 1000, 2)
		f.pay(t, "1", approvalDestination).want(t, "the second in 24 hours", "queued", "")
		f.pay(t, "1", approvalDestination).want(t, "the third in 24 hours", "needs_approval",
			"over the 2 payouts limit for 24 hours (3 in the last 24 hours)")
	})
}

// A payout that went out without approval, created at the SQL time given, worth amount USD: before a test sets Auto,
// whose approval guard queues a payout only as it is created.
func (f approvalFixture) insertPast(t *testing.T, amount, at string) {
	t.Helper()
	f.insertPastWorth(t, amount, amount, at)
}

func (f approvalFixture) insertPastWorth(t *testing.T, amount, usd, at string) {
	t.Helper()
	testutil.MustExec(t, f.DB, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, kind, external_id, amount, destination_type,
			destination_address, fee_policy, status, next_attempt_at, requested_by, usd_value, created_at, updated_at)
		VALUES (gen_random_uuid(), ?, ?, 'payout', gen_random_uuid()::text, ?::numeric, 'address', ?, 'normal',
		        'queued', now(), 'approval-test', ?::numeric, `+at+`, `+at+`)`,
		f.payoutNetwork, f.asset, amount, approvalDestination, usd)
}

// The payout asset's coin: its code and id.
func (f approvalFixture) coin(t *testing.T) (string, uuid.UUID) {
	t.Helper()
	var coin struct {
		Code string
		ID   uuid.UUID
	}
	if err := f.DB.Raw(`SELECT coin.code, coin.id FROM chain_assets AS asset JOIN coins AS coin ON coin.id = asset.coin_id
	                     WHERE asset.id = ?`, f.asset).Scan(&coin).Error; err != nil {
		t.Fatal(err)
	}
	return coin.Code, coin.ID
}

// The origin-exposure check's attack: the coin's price sources moved to a market worth nothing, through the console's own
// door, so its fresh price values the whole treasury at 0.00 USD under the shipped limits. The payout waits instead.
func TestAPriceSourceRemappedToACheapMarketHoldsThePayouts(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	code, coin := f.coin(t)
	setPayoutApproval(t, f.DB, "auto", "5000", "10000", "25000", 60, 500)
	priceAsset(t, f.DB, f.asset, "3000")
	f.pay(t, "1", approvalDestination).want(t, "a payout at the coin's own price", "queued", "")

	sources, reason := map[string]string{"bitstamp": "shibusd", "gemini": "shibusd"}, "the venue renamed its pair"
	event := testutil.ConsoleAuditEvent(t, f.DB, "admin_console.coins.price_sources", "coin", coin.String(),
		map[string]any{"rate_sources": sources, "reason": reason})
	if _, err := ops.SetCoinRateSources(context.Background(), f.DB, ops.SetCoinRateSourcesRequest{
		CoinID: coin, RateSources: sources, Operator: "operator:console", Reason: reason, ConsoleAuditEventID: event,
	}); err != nil {
		t.Fatal(err)
	}
	// The collector's next polls: the cheap market, fresh and agreeing on both venues.
	for _, provider := range []string{"bitstamp", "gemini"} {
		testutil.MustExec(t, f.DB, `
			INSERT INTO market_rate_provider_polls (provider, fence, next_poll_at, last_attempt_at)
			VALUES (?, 1, now() + interval '1 minute', now()) ON CONFLICT (provider) DO NOTHING`, provider)
		testutil.MustExec(t, f.DB, `
			INSERT INTO market_rate_observations (coin_id, provider, instrument, price, source_updated_at, received_at)
			VALUES (?, ?, 'shibusd', 0.00001, now() - interval '5 seconds', now() - interval '5 seconds')
			ON CONFLICT (coin_id, provider) DO UPDATE
			   SET instrument = EXCLUDED.instrument, price = EXCLUDED.price,
			       source_updated_at = EXCLUDED.source_updated_at, received_at = EXCLUDED.received_at`, coin, provider)
	}
	held := f.pay(t, "100", approvalDestination)
	held.want(t, "the treasury at the cheap price", "needs_approval",
		"the price sources of "+code+" changed in the last 24 hours")
	if held.USDValue == nil || *held.USDValue != "0" {
		t.Fatalf("100 at 0.00001 USD is worth %v USD, want 0", held.USDValue)
	}
}

// With no source changed, a price more than 25% below the highest the coin's payouts were valued at in 24 hours waits;
// one within that, a payout under a dollar and one older than 24 hours set no bar.
func TestAPriceFarBelowItsRecentPayoutsWaits(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	code, _ := f.coin(t)
	const wide = "1000000000"
	f.insertPastWorth(t, "1", "9000", `clock_timestamp() - interval '24 hours 1 minute'`)
	setPayoutApproval(t, f.DB, "auto", wide, wide, wide, 1000, 1000)
	priceAsset(t, f.DB, f.asset, "3000")
	f.pay(t, "0.0003", approvalDestination).want(t, "a payout of 0.90 USD", "queued", "")
	priceAsset(t, f.DB, f.asset, "1000")
	f.pay(t, "1", approvalDestination).want(t, "no payout of a dollar or more in 24 hours", "queued", "")
	priceAsset(t, f.DB, f.asset, "3000")
	f.pay(t, "1", approvalDestination).want(t, "the price back up", "queued", "")
	priceAsset(t, f.DB, f.asset, "2250")
	f.pay(t, "1", approvalDestination).want(t, "25% below, not more", "queued", "")
	priceAsset(t, f.DB, f.asset, "2249.99")
	f.pay(t, "1", approvalDestination).want(t, "more than 25% below", "needs_approval",
		"the "+code+" USD rate 2249.99 is more than 25% below 3000, its highest in 24 hours")
}

// The catalog's networks under their own ids, with each asset's payouts on, priced by price.
func seedListedTokens(
	t *testing.T, price repositories.USDPrice, tokens map[string]catalogAsset,
) (approvalFixture, map[string]uuid.UUID) {
	t.Helper()
	db := seededCatalog(t)
	ids := seedCatalogAssets(t, db, tokens)
	testutil.MustExec(t, db, `UPDATE chain_assets SET withdraw_enabled = true`)
	networks := map[uuid.UUID]bool{}
	for _, token := range tokens {
		networks[token.network] = true
	}
	store := repositoriestest.NewExternalStore(t, db, slices.Collect(maps.Keys(networks))...).PriceWith(price)
	return approvalFixture{DB: db, store: store}, ids
}

func evmToken(network, coin, contract string) catalogAsset {
	return catalogAsset{uuid.MustParse(network), coin, "evm:erc20:" + contract, models.AssetStandardEVMERC20,
		`{"contract_address":"` + contract + `"}`}
}

func tronToken(network, coin, contract string) catalogAsset {
	return catalogAsset{uuid.MustParse(network), coin, "tron:trc20:" + contract, models.AssetStandardTronTRC20,
		`{"contract_address":"` + contract + `"}`}
}

func solanaToken(network, coin, mint string) catalogAsset {
	const program = "TokenkegQfeZyiNwAJbNbGKPFXCWuBvf9Ss623VQ5DA"
	return catalogAsset{uuid.MustParse(network), coin, "solana:" + program + ":" + mint, models.AssetStandardSolanaSPL,
		`{"token_program_id":"` + program + `","mint":"` + mint + `"}`}
}

const (
	approvalTronDestination   = "TSKvjhQNDANJveNSCZKTrUPDYKQEN8WYR4"
	approvalSolanaDestination = "9WzDXwBbmkg8ZTbNMqUxvQRAyrZzDsGYdLVL9zYtAWWM"
)

func approvalDestinationOn(token catalogAsset) string {
	switch token.standard {
	case models.AssetStandardTronTRC20:
		return approvalTronDestination
	case models.AssetStandardSolanaSPL:
		return approvalSolanaDestination
	}
	return approvalDestination
}

// Under Auto with no price source, a payout of the real USDT or USDC goes at its amount in USD, to the cent, and the
// limits hold it as any other. Another contract listed as usdt or usdc waits for a price, and so does a real contract's
// address on a network it is not on.
func TestTheRealUSDTAndUSDCCountAsOneUSDByContract(t *testing.T) {
	t.Parallel()
	const (
		tronUSDT   = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
		ethUSDT    = "0xdac17f958d2ee523a2206206994597c13d831ec7"
		ethUSDC    = "0xa0b86991c6218b36c1d19d4a2e9eb0ce3606eb48"
		solanaUSDC = "EPjFWdd5AufqSSqeM2qN1xzybapC8G4wEGGkZwyTDt1v"
	)
	counted := map[string]catalogAsset{
		"tron usdt":     tronToken(chainids.TronMainnetBlockchainID, "usdt", tronUSDT),
		"nile usdt":     tronToken(chainids.TronNileBlockchainID, "usdt", "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"),
		"ethereum usdt": evmToken(chainids.EthereumMainnetBlockchainID, "usdt", ethUSDT),
		"ethereum usdc": evmToken(chainids.EthereumMainnetBlockchainID, "usdc", ethUSDC),
		"sepolia usdc":  evmToken(chainids.EthereumSepoliaBlockchainID, "usdc", "0x1c7d4b196cb0c7b01d743fbc6116a902379c7238"),
		"bsc usdt":      evmToken(chainids.BSCMainnetBlockchainID, "usdt", "0x55d398326f99059ff775485246999027b3197955"),
		"bsc usdc":      evmToken(chainids.BSCMainnetBlockchainID, "usdc", "0x8ac76a51cc950d9822d68b83fe1ad97b32cd580d"),
		"solana usdt":   solanaToken(chainids.SolanaMainnetBlockchainID, "usdt", "Es9vMFrzaCERmJfrF4H2FYD4KCoNkY11McCe8BenwNYB"),
		"solana usdc":   solanaToken(chainids.SolanaMainnetBlockchainID, "usdc", solanaUSDC),
		"devnet usdc":   solanaToken(chainids.SolanaDevnetBlockchainID, "usdc", "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU"),
	}
	other := map[string]catalogAsset{
		"another contract listed as usdt on tron": tronToken(chainids.TronMainnetBlockchainID, "usdt", "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"),
		"another contract listed as usdc on ethereum": evmToken(chainids.EthereumMainnetBlockchainID, "usdc",
			"0x00000000000000000000000000000000000000c1"),
		"tron's usdt contract on nile":        tronToken(chainids.TronNileBlockchainID, "usdt", tronUSDT),
		"ethereum's usdt contract on bsc":     evmToken(chainids.BSCMainnetBlockchainID, "usdt", ethUSDT),
		"ethereum's usdc contract on sepolia": evmToken(chainids.EthereumSepoliaBlockchainID, "usdc", ethUSDC),
		"solana's usdc mint on devnet":        solanaToken(chainids.SolanaDevnetBlockchainID, "usdc", solanaUSDC),
	}
	tokens := maps.Clone(counted)
	maps.Copy(tokens, other)
	var asked []string
	f, ids := seedListedTokens(t, func(_ context.Context, _ *gorm.DB, code string) (*decimal.Decimal, error) {
		asked = append(asked, code)
		return nil, nil
	}, tokens)
	const wide = "1000000"
	setPayoutApproval(t, f.DB, "auto", wide, wide, wide, 1000, 1000)
	for name, token := range counted {
		f.asset = ids[name]
		paid := f.pay(t, "12.345", approvalDestinationOn(token))
		paid.want(t, name, "queued", "")
		if paid.USDValue == nil || *paid.USDValue != "12.35" {
			t.Fatalf("%s: a payout of 12.345 counts %v USD, want 12.35", name, paid.USDValue)
		}
	}
	if len(asked) != 0 {
		t.Fatalf("the price of %v was asked for a token that counts as 1 USD", asked)
	}
	for name, token := range other {
		f.asset = ids[name]
		held := f.pay(t, "1", approvalDestinationOn(token))
		held.want(t, name, "needs_approval", "no fresh USD rate for "+token.coin)
		if held.USDValue != nil {
			t.Fatalf("%s counts %s USD with no price", name, *held.USDValue)
		}
	}

	f.asset = ids["nile usdt"]
	// The Tron mainnet and Nile payouts above went to this destination: 24.70 USD.
	setPayoutApproval(t, f.DB, "auto", "5024.70", wide, wide, 1000, 1000)
	f.pay(t, "5000.01", approvalTronDestination).want(t, "a cent over the limit", "needs_approval",
		"over the 5,024.70 USD limit for one destination (5,024.71 USD to it in 24 hours)")
	f.pay(t, "5000", approvalTronDestination).want(t, "the limit itself", "queued", "")
	setPayoutApproval(t, f.DB, "manual", wide, wide, wide, 1000, 1000)
	f.pay(t, "1", approvalTronDestination).want(t, "the real USDT under Manual", "needs_approval",
		"every payout needs an operator's approval")
}

// A coin's price down 30% and its price sources changed hold its payouts, but not those of the real USDT, whose value
// no price source decides.
func TestAPriceChangeHoldsNoPayoutOfTheRealUSDT(t *testing.T) {
	t.Parallel()
	f, ids := seedListedTokens(t, rates.FreshUSDPrices(rates.DefaultPolicy()), map[string]catalogAsset{
		"usdt": tronToken(chainids.TronNileBlockchainID, "usdt", "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"),
		"trx": {uuid.MustParse(chainids.TronNileBlockchainID), "trx", "native", models.AssetStandardNative,
			`{"kind":"native"}`},
	})
	setPayoutApproval(t, f.DB, "auto", "5000", "10000", "25000", 60, 500)
	pay := func(coin, price string) approvalOutcome {
		t.Helper()
		f.asset = ids[coin]
		priceAsset(t, f.DB, f.asset, price)
		return f.pay(t, "10", approvalTronDestination)
	}
	for coin := range ids {
		pay(coin, "1").want(t, coin+" at 1 USD", "queued", "")
	}
	pay("trx", "0.7").want(t, "trx 30% down", "needs_approval",
		"the trx USD rate 0.7 is more than 25% below 1, its highest in 24 hours")
	pay("usdt", "0.7").want(t, "the real USDT 30% down", "queued", "")

	for coin := range ids {
		sources, reason := map[string]string{"gemini": coin + "nusd"}, "the venue renamed its pair"
		id := chainids.DeriveCoinID(coin)
		if _, err := ops.SetCoinRateSources(context.Background(), f.DB, ops.SetCoinRateSourcesRequest{
			CoinID: id, RateSources: sources, Operator: "operator:console", Reason: reason,
			ConsoleAuditEventID: testutil.ConsoleAuditEvent(t, f.DB, "admin_console.coins.price_sources", "coin", id.String(),
				map[string]any{"rate_sources": sources, "reason": reason}),
		}); err != nil {
			t.Fatal(err)
		}
	}
	pay("trx", "1").want(t, "trx with new price sources", "needs_approval",
		"the price sources of trx changed in the last 24 hours")
	pay("usdt", "1").want(t, "the real USDT with new price sources", "queued", "")
}

// Sweeps and gas top-ups share the table, and none of them counts toward a payout limit.
func TestTheLimitsCountMerchantPayoutsAlone(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	setPayoutApproval(t, f.DB, "auto", "1000000", "1000000", "1000000", 1, 1)
	f.MustInsert(t, f.Sweep())
	other, address := f.NewWallet(t, "approval-second-customer")
	f.MustInsert(t, f.SweepFrom(other, address))
	f.pay(t, "1", approvalDestination).want(t, "the only payout this hour", "queued", "")
	f.pay(t, "1", approvalDestination).want(t, "the second payout", "needs_approval",
		"over the 1 payouts hourly limit (2 in the last hour)")
}

// Under Auto an asset with no fresh USD rate cannot be held to a limit, so its payouts wait; Off and Manual need none.
func TestTheModesAndAPayoutWithNoFreshRate(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	var code string
	if err := f.DB.Raw(`SELECT coin.code FROM chain_assets AS asset JOIN coins AS coin ON coin.id = asset.coin_id
	                     WHERE asset.id = ?`, f.asset).Scan(&code).Error; err != nil {
		t.Fatal(err)
	}
	setPayoutApproval(t, f.DB, "auto", "5000", "10000", "25000", 60, 500)
	priced := f.pay(t, "12.5", approvalDestination)
	priced.want(t, "a priced payout under Auto", "queued", "")
	if priced.USDValue == nil || *priced.USDValue != "12.5" {
		t.Fatalf("a payout of 12.5 at 1 USD is worth %v USD, want 12.5", priced.USDValue)
	}

	// One fresh source is degraded, not fresh.
	testutil.MustExec(t, f.DB, `
		UPDATE market_rate_observations SET received_at = now() - interval '10 minutes',
		       source_updated_at = now() - interval '10 minutes'
		 WHERE provider = 'kraken' AND coin_id = (SELECT coin_id FROM chain_assets WHERE id = ?)`, f.asset)
	unpriced := f.pay(t, "1", approvalDestination)
	unpriced.want(t, "a payout with no fresh rate", "needs_approval", "no fresh USD rate for "+code)
	if unpriced.USDValue != nil {
		t.Fatalf("a payout with no fresh rate is worth %s USD", *unpriced.USDValue)
	}

	setPayoutApproval(t, f.DB, "off", "5000", "10000", "25000", 60, 500)
	f.pay(t, "1000000", approvalDestination).want(t, "anything under Off", "queued", "")
	setPayoutApproval(t, f.DB, "manual", "5000", "10000", "25000", 60, 500)
	priceAsset(t, f.DB, f.asset, "1")
	f.pay(t, "1", approvalDestination).want(t, "anything under Manual", "needs_approval",
		"every payout needs an operator's approval")
}

// Every create under Auto waits for the install's lock, so five payouts of 4,000 USD, each within its destination's
// limit, pass the 10,000 USD hour one at a time: two go and three wait, however the five race.
func TestFiveConcurrentPayoutsPassTheHourlyLimitOneAtATime(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	setPayoutApproval(t, f.DB, "auto", "5000", "10000", "1000000", 1000, 1000)
	destinations := []string{
		approvalDestination, approvalOther, "0x3333333333333333333333333333333333333333",
		"0x4444444444444444444444444444444444444444", "0x5555555555555555555555555555555555555555",
	}
	gate := f.DB.Begin()
	defer gate.Rollback()
	if err := gate.Exec(repositories.PayoutApprovalLock).Error; err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	errs := make(chan error, len(destinations))
	for _, destination := range destinations {
		wg.Add(1)
		go func(destination string) {
			defer wg.Done()
			_, err := f.store.CreateQueuedWithdrawal(context.Background(), repositories.CreateWithdrawalParams{
				ExternalID: testutil.NewExternalID(), AssetID: f.asset,
				Amount: testutil.MustParseExactAmount("4000"), DestinationAddress: destination,
				FeePolicy: "normal", RequestedBy: "approval-race",
			})
			errs <- err
		}(destination)
	}
	// Without the lock the five would run at once, each reading nothing before it, and all five would go.
	waitForAdvisoryWaiters(t, f.DB, len(destinations))
	gate.Rollback()
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("a racing payout: %v", err)
		}
	}
	var counts []struct {
		Status string
		N      int
	}
	if err := f.DB.Raw(`SELECT status, count(*) AS n FROM withdrawals WHERE requested_by = 'approval-race'
	                     GROUP BY status ORDER BY status`).Scan(&counts).Error; err != nil {
		t.Fatal(err)
	}
	if len(counts) != 2 || counts[0].Status != "needs_approval" || counts[0].N != 3 ||
		counts[1].Status != "queued" || counts[1].N != 2 {
		t.Fatalf("five racing payouts of 4,000 USD under a 10,000 USD hour: %+v, want 2 queued and 3 held", counts)
	}
}

// A payout the install's lock holder has not committed yet still counts: the next create waits for it, then reads it.
func TestACreateUnderAutoWaitsForAnUncommittedPayout(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	setPayoutApproval(t, f.DB, "auto", "1000000", "10000", "1000000", 1000, 1000)
	winner := f.DB.Begin()
	defer winner.Rollback()
	if err := winner.Exec(repositories.PayoutApprovalLock).Error; err != nil {
		t.Fatal(err)
	}
	if err := winner.Exec(`
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, kind, external_id, amount, destination_type,
			destination_address, fee_policy, status, next_attempt_at, requested_by, usd_value)
		VALUES (gen_random_uuid(), ?, ?, 'payout', gen_random_uuid()::text, 8000, 'address', ?, 'normal',
		        'queued', now(), 'approval-winner', 8000)`,
		f.payoutNetwork, f.asset, approvalOther).Error; err != nil {
		t.Fatal(err)
	}
	type created struct {
		id  uuid.UUID
		err error
	}
	done := make(chan created, 1)
	go func() {
		stored, err := f.store.CreateQueuedWithdrawal(context.Background(), repositories.CreateWithdrawalParams{
			ExternalID: testutil.NewExternalID(), AssetID: f.asset,
			Amount: testutil.MustParseExactAmount("4000"), DestinationAddress: approvalDestination,
			FeePolicy: "normal", RequestedBy: "approval-test",
		})
		done <- created{stored.ResourceID, err}
	}()
	waitForAdvisoryWaiters(t, f.DB, 1)
	if err := winner.Commit().Error; err != nil {
		t.Fatal(err)
	}
	behind := <-done
	if behind.err != nil {
		t.Fatal(behind.err)
	}
	var outcome approvalOutcome
	if err := f.DB.Raw(`SELECT status, approval_reason, next_attempt_at FROM withdrawals WHERE id = ?`, behind.id).
		Scan(&outcome).Error; err != nil {
		t.Fatal(err)
	}
	outcome.want(t, "the create behind an uncommitted 8,000", "needs_approval",
		"over the 10,000 USD hourly limit (12,000 USD in the last hour)")
}

func waitForAdvisoryWaiters(t *testing.T, db *gorm.DB, want int) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for {
		var waiting int
		if err := db.Raw(`
			SELECT count(*) FROM pg_stat_activity
			 WHERE datname = current_database() AND wait_event_type = 'Lock' AND wait_event = 'advisory'`).
			Scan(&waiting).Error; err != nil {
			t.Fatal(err)
		}
		if waiting >= want {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("%d creates wait on the install's payout lock, want %d: a create under Auto took no lock",
				waiting, want)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// What the schema holds a held payout to: a reason, nothing signed, and only an approval or a rejection out.
func TestTheSchemaKeepsAHeldPayoutHeld(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	setPayoutApproval(t, f.DB, "manual", "5000", "10000", "25000", 60, 500)
	held := f.pay(t, "1", approvalDestination)
	held.want(t, "a payout under Manual", "needs_approval", "every payout needs an operator's approval")
	var id string
	if err := f.DB.Raw(`SELECT id::text FROM withdrawals WHERE status = 'needs_approval'`).Scan(&id).Error; err != nil {
		t.Fatal(err)
	}
	refused := func(what, statement, want string, args ...any) {
		t.Helper()
		err := f.DB.Transaction(func(tx *gorm.DB) error { return tx.Exec(statement, args...).Error })
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("%s: %v, want a refusal naming %q", what, err, want)
		}
	}
	// Every lane's claim moves a payout from queued to signing; from needs_approval the schema refuses it.
	refused("a claim of a held payout", `
		UPDATE withdrawals SET status = 'signing', lease_owner = 'lane', lease_acquired_at = now(),
		       lease_expires_at = now() + interval '1 minute', lease_fencing_token = lease_fencing_token + 1,
		       attempt_count = attempt_count + 1, last_attempt_at = now(), next_attempt_at = NULL
		 WHERE id = ?`, "invalid withdrawal status transition needs_approval -> signing", id)
	refused("a queue without an approval", `
		UPDATE withdrawals SET status = 'queued', next_attempt_at = now() WHERE id = ?`,
		"only an approval queues a payout that waits for one", id)
	refused("a new reason", `UPDATE withdrawals SET approval_reason = 'another' WHERE id = ?`,
		"only an open recovery sends a payout to approval", id)
	refused("an approval that stays held", `
		UPDATE withdrawals SET approved_by = 'someone', approved_at = now() WHERE id = ?`,
		"a payout's approval record is set once", id)
	refused("a held payout with no reason", `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, external_id, amount,
		       destination_type, destination_address, fee_policy, status, requested_by)
		VALUES (gen_random_uuid(), ?, ?, 'payout', gen_random_uuid()::text, 1, 'address', ?, 'normal',
		        'needs_approval', 'approval-test')`, "ck_withdrawals_approval",
		f.payoutNetwork, f.asset, approvalDestination)
	approve := `
		UPDATE withdrawals SET status = 'queued', approved_by = ?, approved_at = clock_timestamp(),
		       next_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`
	refused("an approval no console row records", approve, "only an approval queues a payout that waits for one",
		"owner@example.test", id)
	testutil.ConsoleAuditEvent(t, f.DB, "admin_console.withdrawals.approve", "withdrawal", id,
		map[string]any{"reason": "finance checked the customer"})
	refused("an approval by another than the console's person", approve,
		"only an approval queues a payout that waits for one", "someone@example.test", id)
	testutil.MustExec(t, f.DB, approve, "owner@example.test", id)
	refused("a second approval", `UPDATE withdrawals SET approved_by = 'another' WHERE id = ?`,
		"a payout's approval record is set once", id)
}

// The shipped mode and limits, for a new install and an upgraded one alike: the template's mode is the tests' own.
func TestTheMigrationShipsAutoWithinTheLimits(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	var settings models.PayoutApprovalSettings
	if err := db.Raw(`SELECT * FROM payout_approval_settings`).Scan(&settings).Error; err != nil {
		t.Fatal(err)
	}
	if settings.ChangedBy != nil || settings.Destination24hUSD.String() != "5000" ||
		settings.InstallHourUSD.String() != "10000" || settings.InstallDayUSD.String() != "25000" ||
		settings.InstallHourPayouts != 60 || settings.InstallDayPayouts != 500 ||
		settings.NewDestinations24hUSD.String() != "1000" || settings.KnownAfterDays != 3 {
		t.Fatalf("the shipped limits: %+v", settings)
	}
	shipped := migrationUpText(t, "_baseline")
	if !strings.Contains(shipped, "VALUES ('auto', 5000, 10000, 25000, 60, 500)") {
		t.Fatal("the baseline no longer ships Auto with 5,000, 10,000, 25,000, 60 and 500")
	}
	budget := migrationUpText(t, "_waits_past_a_daily_budget")
	if !strings.Contains(budget, "new_destinations_24h_usd numeric NOT NULL DEFAULT 1000,") ||
		!strings.Contains(budget, "known_after_days integer NOT NULL DEFAULT 3,") {
		t.Fatal("the new-address budget no longer ships 1,000 USD and 3 days")
	}
	if err := db.Exec(`INSERT INTO payout_approval_settings (id, mode, destination_24h_usd, install_hour_usd,
	                   install_day_usd, install_hour_payouts, install_day_payouts, new_destinations_24h_usd,
	                   known_after_days) VALUES (false, 'auto', 1, 1, 1, 1, 1, 1, 1)`).
		Error; err == nil || !strings.Contains(err.Error(), "ck_payout_approval_settings_one_row") {
		t.Fatalf("a second settings row: %v", err)
	}
	if err := db.Exec(`UPDATE payout_approval_settings SET install_day_usd = 'NaN'`).Error; err == nil ||
		!strings.Contains(err.Error(), "ck_payout_approval_settings_limits") {
		t.Fatalf("a NaN limit: %v", err)
	}
}

// Tests write as the schema owner; the api creates payouts as fiatless_runtime, which must read the settings and the
// rates and take the lock.
func TestTheApprovalRunsAsTheRoleItActuallyHas(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	setPayoutApproval(t, f.DB, "auto", "5000", "10000", "25000", 60, 500)
	testutil.WithPostgresRole(t, f.DB, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		asRuntime := f
		asRuntime.DB = runtime
		asRuntime.store = repositoriestest.NewExternalStore(t, runtime, f.payoutNetwork).PriceWith(rates.FreshUSDPrices(rates.DefaultPolicy()))
		asRuntime.pay(t, "4000", approvalDestination).want(t, "a payout as the runtime", "queued", "")
		asRuntime.pay(t, "4000", approvalDestination).want(t, "the next as the runtime", "needs_approval",
			"over the 5,000 USD limit for one destination (8,000 USD to it in 24 hours)")
	})
}

func migrationUpText(t *testing.T, slug string) string {
	t.Helper()
	names, err := filepath.Glob(filepath.Join(testutil.MigrationsDir(t), "*"+slug+".up.sql"))
	if err != nil || len(names) != 1 {
		t.Fatalf("the migration *%s: %v %v", slug, names, err)
	}
	text, err := os.ReadFile(names[0])
	if err != nil {
		t.Fatal(err)
	}
	return string(text)
}

// The origin-exposure check's C-4: the api decides the approval, and the database decides it again, so the runtime's
// password alone queues no payout the approval would hold: past a limit at the USD value it is written with, under
// Manual, unpriced, created before its insert to leave the windows, approved at its insert, or past the queue. Held for
// approval, any payout goes in.
func TestTheRuntimesPasswordAloneQueuesNoPayoutTheApprovalWouldHold(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	setPayoutApproval(t, f.DB, "auto", "5000", "10000", "25000", 60, 500)
	asRuntime := func(run func(insert func(status string, usd any, at string, reason any) error)) {
		testutil.WithPostgresRole(t, f.DB, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			run(func(status string, usd any, at string, reason any) error {
				return runtime.Exec(`
					INSERT INTO withdrawals (
						id, blockchain_id, chain_asset_id, kind, external_id, amount, destination_type,
						destination_address, fee_policy, status, next_attempt_at, requested_by, usd_value,
						approval_reason, created_at, updated_at)
					VALUES (gen_random_uuid(), ?, ?, 'payout', gen_random_uuid()::text, 1, 'address', ?, 'normal', ?,
					        CASE WHEN ? = 'queued' THEN now() END, 'runtime', ?::numeric, ?, `+at+`, `+at+`)`,
					f.payoutNetwork, f.asset, approvalDestination, status, status, usd, reason).Error
			})
		})
	}
	asRuntime(func(insert func(string, any, string, any) error) {
		if err := insert("queued", "4000", "now()", nil); err != nil {
			t.Fatalf("a priced payout within the limits: %v", err)
		}
		for _, refused := range []struct {
			what, status string
			usd          any
			at           string
			reason       any
			fence        string
		}{
			{"past the destination's limit", "queued", "1000.01", "now()", nil, "payout_within_the_approval_limits"},
			{"with no USD value", "queued", nil, "now()", nil, "payout_waits_for_approval"},
			{"created a day before its insert", "queued", "1", "now() - interval '25 hours'", nil,
				"payout_waits_for_approval"},
			{"approved at its insert", "queued", "1", "now()", "a reason no approval gave", "payout_waits_for_approval"},
			{"signing at its insert", "signing", "1", "now()", nil, "payout_waits_for_approval"},
		} {
			testutil.RequireRefusal(t, insert(refused.status, refused.usd, refused.at, refused.reason), "23514",
				refused.fence, "a payout "+refused.what)
		}
		if err := insert("needs_approval", "1000000", "now()", "held by hand"); err != nil {
			t.Fatalf("a held payout: %v", err)
		}
	})
	// Each limit refuses on its own, the others wide: the queued 4,000 USD fills the one under test.
	const wide = "1000000000"
	for _, limit := range []struct {
		what          string
		hour, day     string
		hourly, daily int
	}{
		{"the install's USD in an hour", "4000", wide, 1000, 1000},
		{"the install's USD in 24 hours", wide, "4000", 1000, 1000},
		{"the install's payouts in an hour", wide, wide, 1, 1000},
		{"the install's payouts in 24 hours", wide, wide, 1000, 1},
	} {
		setPayoutApproval(t, f.DB, "auto", wide, limit.hour, limit.day, limit.hourly, limit.daily)
		asRuntime(func(insert func(string, any, string, any) error) {
			testutil.RequireRefusal(t, insert("queued", "0.01", "now()", nil), "23514",
				"payout_within_the_approval_limits", "a payout past "+limit.what)
		})
	}
	setPayoutApproval(t, f.DB, "manual", "5000", "10000", "25000", 60, 500)
	asRuntime(func(insert func(string, any, string, any) error) {
		testutil.RequireRefusal(t, insert("queued", "1", "now()", nil), "23514", "payout_waits_for_approval",
			"a queued payout under Manual")
	})
	setPayoutApproval(t, f.DB, "off", "5000", "10000", "25000", 60, 500)
	asRuntime(func(insert func(string, any, string, any) error) {
		if err := insert("queued", nil, "now()", nil); err != nil {
			t.Fatalf("a payout under Off: %v", err)
		}
	})
}

// A writer that skips the api counts under the install's lock too: its insert behind an uncommitted payout waits for
// it, then counts it.
func TestAnInsertUnderAutoWaitsForTheInstallsLock(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	setPayoutApproval(t, f.DB, "auto", "1000000", "10000", "1000000", 1000, 1000)
	insert := func(writer *gorm.DB, usd string) error {
		return writer.Exec(`
			INSERT INTO withdrawals (
				id, blockchain_id, chain_asset_id, kind, external_id, amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, requested_by, usd_value)
			VALUES (gen_random_uuid(), ?, ?, 'payout', gen_random_uuid()::text, 1, 'address', ?, 'normal',
			        'queued', now(), 'approval-writer', ?::numeric)`,
			f.payoutNetwork, f.asset, approvalDestination, usd).Error
	}
	winner := f.DB.Begin()
	defer winner.Rollback()
	if err := insert(winner, "8000"); err != nil {
		t.Fatal(err)
	}
	behind := make(chan error, 1)
	go func() { behind <- insert(f.DB, "4000") }()
	waitForAdvisoryWaiters(t, f.DB, 1)
	if err := winner.Commit().Error; err != nil {
		t.Fatal(err)
	}
	testutil.RequireRefusal(t, <-behind, "23514", "payout_within_the_approval_limits",
		"an insert behind an uncommitted 8,000 USD under a 10,000 USD hour")
}

// A held payout leaves for the queue only by a person's approval in the console: the runtime's password alone, naming
// any approver, cannot queue it, nor can a console row of rejecting it or of approving another payout.
func TestOnlyAPersonsConsoleApprovalQueuesAHeldPayout(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	setPayoutApproval(t, f.DB, "manual", "5000", "10000", "25000", 60, 500)
	f.pay(t, "1", approvalDestination).want(t, "a payout under Manual", "needs_approval",
		"every payout needs an operator's approval")
	var id string
	if err := f.DB.Raw(`SELECT id::text FROM withdrawals WHERE status = 'needs_approval'`).Scan(&id).Error; err != nil {
		t.Fatal(err)
	}
	approve := func(approver string) (err error) {
		testutil.WithPostgresRole(t, f.DB, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			err = runtime.Exec(`
				UPDATE withdrawals SET status = 'queued', approved_by = ?, approved_at = clock_timestamp(),
				       next_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
				 WHERE id = ?`, approver, id).Error
		})
		return err
	}
	const refusal = "only an approval queues a payout that waits for one"
	testutil.RequireRefusal(t, approve("owner@example.test"), "23514", refusal, "an approval no person made")
	reason := map[string]any{"reason": "finance checked the customer"}
	testutil.ConsoleAuditEvent(t, f.DB, "admin_console.withdrawals.reject", "withdrawal", id, reason)
	testutil.ConsoleAuditEvent(t, f.DB, "admin_console.withdrawals.approve", "withdrawal", uuid.NewString(), reason)
	testutil.RequireRefusal(t, approve("owner@example.test"), "23514", refusal, "an approval of another payout")
	testutil.ConsoleAuditEvent(t, f.DB, "admin_console.withdrawals.approve", "withdrawal", id, reason)
	testutil.RequireRefusal(t, approve("someone@example.test"), "23514", refusal, "an approval by another person")
	if err := approve("owner@example.test"); err != nil {
		t.Fatalf("the approval the console recorded: %v", err)
	}
}

// A create reads the settings shared to its commit, so a change made meanwhile waits for it, and the approval guard
// judges the payout under the settings the create decided by.
func TestASettingsChangeWaitsForACreateThatReadThem(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	setPayoutApproval(t, f.DB, "auto", "5000", "10000", "25000", 60, 500)
	gate := f.DB.Begin()
	defer gate.Rollback()
	if err := gate.Exec(repositories.PayoutApprovalLock).Error; err != nil {
		t.Fatal(err)
	}
	created := make(chan error, 1)
	go func() {
		_, err := f.store.CreateQueuedWithdrawal(context.Background(), repositories.CreateWithdrawalParams{
			ExternalID: testutil.NewExternalID(), AssetID: f.asset, Amount: testutil.MustParseExactAmount("1"),
			DestinationAddress: approvalDestination, FeePolicy: "normal", RequestedBy: "approval-reader",
		})
		created <- err
	}()
	waitForAdvisoryWaiters(t, f.DB, 1)
	change := f.DB.Begin()
	err := change.Exec(`SET LOCAL lock_timeout = '300ms'`).Error
	if err == nil {
		err = change.Exec(`UPDATE payout_approval_settings SET mode = 'manual'`).Error
	}
	change.Rollback()
	testutil.RequireRefusal(t, err, "55P03", "lock timeout", "a settings change beside a create that read them")
	gate.Rollback()
	if err := <-created; err != nil {
		t.Fatal(err)
	}
	var status string
	if err := f.DB.Raw(`SELECT status FROM withdrawals WHERE requested_by = 'approval-reader'`).Scan(&status).Error; err != nil ||
		status != "queued" {
		t.Fatalf("the create the change waited for: %q %v, want queued", status, err)
	}
}

// A fresh address for each payout of the new-address tests.
func freshDestination(n int) string { return fmt.Sprintf("0x%040d", 900000+n) }

// The owner's warm-up attack: small payouts to fresh addresses, then to one of them again and again, each within every
// other limit, then a large one to it. The payouts to addresses the install has not paid share one budget over 24
// hours, so the large one waits, named a new address; so does the next cent to any new address.
func TestAWarmedUpAddressStillWaitsAsANewAddress(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	const wide = "1000000"
	setPayoutApproval(t, f.DB, "auto", wide, wide, wide, 1000, 1000)
	setNewAddressBudget(t, f.DB, "1000")
	for n := range 9 {
		f.pay(t, "100", freshDestination(n)).want(t, "a small payout to a fresh address", "queued", "")
	}
	warmed := freshDestination(100)
	f.pay(t, "50", warmed).want(t, "the first payout to the warmed address", "queued", "")
	f.pay(t, "50", warmed).want(t, "its second, at the budget", "queued", "")
	f.pay(t, "4000", warmed).want(t, "the large one", "needs_approval",
		"new address, over the 1,000 USD limit for new addresses (5,000 USD to them in 24 hours)")
	f.pay(t, "0.01", freshDestination(200)).want(t, "a cent to another new address", "needs_approval",
		"new address, over the 1,000 USD limit for new addresses (1,000.01 USD to them in 24 hours)")
}

// An address a person approved a payout to is known: its payouts never wait as a new address's, and count in no new
// address's budget, which stays whole for the next new address.
func TestAKnownAddressIsNeverHeldAsANewOne(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	known := freshDestination(1)
	setPayoutApproval(t, f.DB, "manual", "5000", "10000", "25000", 60, 500)
	f.pay(t, "1", known).want(t, "a payout under Manual", "needs_approval", "every payout needs an operator's approval")
	var held string
	if err := f.DB.Raw(`SELECT id::text FROM withdrawals WHERE status = 'needs_approval'`).Scan(&held).Error; err != nil {
		t.Fatal(err)
	}
	testutil.ConsoleAuditEvent(t, f.DB, "admin_console.withdrawals.approve", "withdrawal", held,
		map[string]any{"reason": "finance called the customer"})
	testutil.MustExec(t, f.DB, `
		UPDATE withdrawals SET status = 'queued', approved_by = 'owner@example.test', approved_at = clock_timestamp(),
		       next_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, held)

	const wide = "1000000"
	setPayoutApproval(t, f.DB, "auto", wide, wide, wide, 1000, 1000)
	setNewAddressBudget(t, f.DB, "1000")
	f.pay(t, "4000", known).want(t, "4,000 USD to the known address", "queued", "")
	f.pay(t, "999", freshDestination(2)).want(t, "999 USD to a new address", "queued", "")
	f.pay(t, "4000", known).want(t, "another 4,000 USD to the known address", "queued", "")
	f.pay(t, "1.01", freshDestination(3)).want(t, "past the budget, to a new address", "needs_approval",
		"new address, over the 1,000 USD limit for new addresses (1,000.01 USD to them in 24 hours)")
}

// The budget is the last 24 hours, never a calendar day: a new address's payout of 23 hours and 59 minutes ago counts,
// one of 24 hours and a minute ago does not.
func TestTheNewAddressBudgetIsTheLast24Hours(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	f.insertPast(t, "900", `clock_timestamp() - interval '24 hours 1 minute'`)
	f.insertPast(t, "900", `clock_timestamp() - interval '23 hours 59 minutes'`)
	const wide = "1000000"
	setPayoutApproval(t, f.DB, "auto", wide, wide, wide, 1000, 1000)
	setNewAddressBudget(t, f.DB, "1000")
	f.pay(t, "100", freshDestination(1)).want(t, "the rest of the budget", "queued", "")
	f.pay(t, "0.01", freshDestination(2)).want(t, "a cent past it", "needs_approval",
		"new address, over the 1,000 USD limit for new addresses (1,000.01 USD to them in 24 hours)")
}

// The database stamps each payout with whether its destination was new, whatever its writer says, and keeps the
// stamp: the runtime's password alone can neither free the budget by clearing it, nor queue a payout past it, nor make
// an address known at once by a payout confirmed before it was created.
func TestTheRuntimeCannotSpendPastTheNewAddressBudget(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	const wide = "1000000"
	setPayoutApproval(t, f.DB, "auto", wide, wide, wide, 1000, 1000)
	setNewAddressBudget(t, f.DB, "1000")
	testutil.WithPostgresRole(t, f.DB, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		insert := func(destination, usd string) error {
			return runtime.Exec(`
				INSERT INTO withdrawals (
					id, blockchain_id, chain_asset_id, kind, external_id, amount, destination_type, destination_address,
					fee_policy, status, next_attempt_at, requested_by, usd_value, new_destination)
				VALUES (gen_random_uuid(), ?, ?, 'payout', gen_random_uuid()::text, 1, 'address', ?, 'normal',
				        'queued', now(), 'runtime', ?::numeric, false)`,
				f.payoutNetwork, f.asset, destination, usd).Error
		}
		if err := insert(freshDestination(1), "1000"); err != nil {
			t.Fatalf("a payout at the budget: %v", err)
		}
		testutil.RequireRefusal(t, insert(freshDestination(2), "0.01"), "23514", "payout_within_the_approval_limits",
			"a cent past the new-address budget")
		testutil.RequireRefusal(t, runtime.Exec(`UPDATE withdrawals SET new_destination = false WHERE new_destination`).Error,
			"55000", "withdrawal command identity is immutable", "a cleared stamp")
		var sent uuid.UUID
		if err := runtime.Raw(`SELECT id FROM withdrawals`).Row().Scan(&sent); err != nil {
			t.Fatal(err)
		}
		testutil.ClaimOutboundWithdrawal(t, runtime, sent, "runtime")
		testutil.MustExec(t, runtime, `
			UPDATE withdrawals SET status = 'broadcast', tx_hash = 'sent', broadcast_at = now(), lease_owner = NULL,
			       lease_acquired_at = NULL, lease_expires_at = NULL
			 WHERE id = ?`, sent)
		testutil.RequireRefusal(t, runtime.Exec(`
			UPDATE withdrawals SET status = 'confirmed', chain_transaction_id = gen_random_uuid(),
			       completed_at = created_at - interval '4 days'
			 WHERE id = ?`, sent).Error, "23514", "ck_withdrawals_completed_not_before_created", "a backdated confirmation")
	})
	var stamped bool
	if err := f.DB.Raw(`SELECT new_destination FROM withdrawals WHERE destination_address = ?`, freshDestination(1)).
		Scan(&stamped).Error; err != nil || !stamped {
		t.Fatalf("a payout to a fresh address its writer called known is stamped new = %v (%v)", stamped, err)
	}
}

// What makes an address known is its own network's, its tag's too: a person's approval of a payout to an XRPL tag
// leaves another tag of the address, and the address with none, new.
func TestAnAddressIsKnownByItsOwnTag(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	address := freshDestination(1)
	testutil.MustExec(t, f.DB, `
		INSERT INTO withdrawals (
			id, blockchain_id, chain_asset_id, kind, external_id, amount, destination_type, destination_address,
			destination_tag, fee_policy, status, next_attempt_at, requested_by, usd_value, approval_reason, approved_by,
			approved_at)
		VALUES (gen_random_uuid(), ?, ?, 'payout', gen_random_uuid()::text, 1, 'address', ?, 7, 'normal', 'queued', now(),
		        'approval-test', 1, 'every payout needs an operator''s approval', 'owner@example.test', now())`,
		f.payoutNetwork, f.asset, address)
	for _, probe := range []struct {
		tag  any
		want bool
	}{{7, true}, {8, false}, {nil, false}} {
		var known bool
		if err := f.DB.Raw(`SELECT public.payout_destination_known(?, ?, ?::bigint)`, f.payoutNetwork, address,
			probe.tag).Scan(&known).Error; err != nil || known != probe.want {
			t.Fatalf("the address with tag %v known = %v (%v), want %v", probe.tag, known, err, probe.want)
		}
	}
	var otherNetwork bool
	if err := f.DB.Raw(`SELECT public.payout_destination_known(?, ?, 7)`, f.Network.BlockchainID, address).Scan(&otherNetwork).
		Error; err != nil || otherNetwork {
		t.Fatalf("the address with its tag is known on another network: %v (%v)", otherNetwork, err)
	}
}

// The approval guard probes each payout's address by key: a plan made while the payouts were few would scan them once
// for every payout a statement writes, so a bulk insert would grow as its square.
func TestTheApprovalGuardProbesAnAddressByKeyOnAFewPayoutsStatistics(t *testing.T) {
	t.Parallel()
	f := seedApprovalFixture(t)
	testutil.MustExec(t, f.DB, `ANALYZE withdrawals`)
	var read int64
	if err := f.DB.Transaction(func(tx *gorm.DB) error {
		before := testutil.RowsRead(t, tx, "withdrawals")
		if err := tx.Exec(`
			INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, amount, destination_type, destination_address,
			                         fee_policy, status, next_attempt_at, requested_by, external_id)
			SELECT gen_random_uuid(), ?, ?, 1, 'address', ?, 'normal', 'queued', now(), 'approval-bulk',
			       gen_random_uuid()::text
			  FROM generate_series(1, 500)`, f.payoutNetwork, f.asset, approvalDestination).Error; err != nil {
			return err
		}
		read = testutil.RowsRead(t, tx, "withdrawals") - before
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	// No payout here makes the address known, and the index the probe reads holds only those that do.
	if read != 0 {
		t.Fatalf("an insert of 500 payouts read %d payouts, want none", read)
	}
}
