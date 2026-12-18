package repositories_test

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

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

func setPayoutApproval(t *testing.T, db *gorm.DB, mode, destination, hour, day string, hourly, daily int) {
	t.Helper()
	testutil.MustExec(t, db, `
		UPDATE payout_approval_settings
		   SET mode = ?, destination_24h_usd = ?::numeric, install_hour_usd = ?::numeric, install_day_usd = ?::numeric,
		       install_hour_payouts = ?, install_day_payouts = ?`, mode, destination, hour, day, hourly, daily)
}

type approvalOutcome struct {
	Status         string  `gorm:"column:status"`
	ApprovalReason *string `gorm:"column:approval_reason"`
	USDValue       *string `gorm:"column:usd_value"`
	NextAttemptAt  *time.Time
}

func (f approvalFixture) pay(t *testing.T, amount, destination string) approvalOutcome {
	t.Helper()
	stored, err := f.store.CreateQueuedWithdrawal(context.Background(), repositoriestest.ExternalClaim("approval-"+uuid.NewString()),
		repositories.CreateWithdrawalParams{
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
		setPayoutApproval(t, f.DB, "auto", wide, wide, "25000", 1000, 1000)
		f.insertPast(t, "20000", `date_trunc('day', clock_timestamp(), 'UTC') - interval '1 second'`)
		f.insertPast(t, "20000", `clock_timestamp() - interval '24 hours 1 minute'`)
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
		setPayoutApproval(t, f.DB, "auto", wide, wide, wide, 1000, 2)
		f.insertPast(t, "1", `date_trunc('day', clock_timestamp(), 'UTC') - interval '1 second'`)
		f.insertPast(t, "1", `clock_timestamp() - interval '24 hours 1 minute'`)
		f.pay(t, "1", approvalDestination).want(t, "the second in 24 hours", "queued", "")
		f.pay(t, "1", approvalDestination).want(t, "the third in 24 hours", "needs_approval",
			"over the 2 payouts limit for 24 hours (3 in the last 24 hours)")
	})
}

// A payout that went out without approval, created at the SQL time given, worth amount USD.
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
	setPayoutApproval(t, f.DB, "auto", wide, wide, wide, 1000, 1000)
	f.insertPastWorth(t, "1", "9000", `clock_timestamp() - interval '24 hours 1 minute'`)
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
			_, err := f.store.CreateQueuedWithdrawal(context.Background(), repositoriestest.ExternalClaim("race-"+uuid.NewString()),
				repositories.CreateWithdrawalParams{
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
		stored, err := f.store.CreateQueuedWithdrawal(context.Background(), repositoriestest.ExternalClaim("behind-"+uuid.NewString()),
			repositories.CreateWithdrawalParams{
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
		"a payout's approval record is set once", id)
	refused("an approval that stays held", `
		UPDATE withdrawals SET approved_by = 'someone', approved_at = now() WHERE id = ?`,
		"a payout's approval record is set once", id)
	refused("a held payout with no reason", `
		INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, external_id, amount,
		       destination_type, destination_address, fee_policy, status, requested_by)
		VALUES (gen_random_uuid(), ?, ?, 'payout', gen_random_uuid()::text, 1, 'address', ?, 'normal',
		        'needs_approval', 'approval-test')`, "ck_withdrawals_approval",
		f.payoutNetwork, f.asset, approvalDestination)
	testutil.MustExec(t, f.DB, `
		UPDATE withdrawals SET status = 'queued', approved_by = 'operator@example.com', approved_at = clock_timestamp(),
		       next_attempt_at = clock_timestamp(), updated_at = clock_timestamp()
		 WHERE id = ?`, id)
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
		settings.InstallHourPayouts != 60 || settings.InstallDayPayouts != 500 {
		t.Fatalf("the shipped limits: %+v", settings)
	}
	shipped := migrationUpText(t, "_baseline")
	if !strings.Contains(shipped, "VALUES ('auto', 5000, 10000, 25000, 60, 500)") {
		t.Fatal("the baseline no longer ships Auto with 5,000, 10,000, 25,000, 60 and 500")
	}
	if err := db.Exec(`INSERT INTO payout_approval_settings (id, mode, destination_24h_usd, install_hour_usd,
	                   install_day_usd, install_hour_payouts, install_day_payouts) VALUES (false, 'auto', 1, 1, 1, 1, 1)`).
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
