package schemarules

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/confirmationworker"
	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The rates task's late USD pass reads every transaction confirmed in the past day, each minute. Over twenty airdrops of
// 10,000 transfers and a 1,000,000-transfer history, all confirmed today: unpriced, on statistics from before them and
// on none, a pass writes at most its batch inside its budget; all priced, on none and on fresh ones, it writes none.
func TestALateUSDRatePassOverTwentyAirdropsFitsItsBudget(t *testing.T) {
	testutil.Budget(t)
	// 2.2 million rows: a server of its own on disk, never a server's memory.
	testutil.StartOwnDiskPostgres(t)
	f, _, _, _ := seedAirdrops(t, 10000, 20, 20, 1000000)
	for _, state := range []struct{ label, sql string }{
		{"statistics from before the airdrops", ""}, {"no statistics", clearStatistics},
	} {
		if state.sql != "" {
			mustExec(t, f.db, state.sql)
		}
		if wrote := lateUSDRatePass(t, f, state.label); wrote < 1 || wrote > 1000 {
			t.Errorf("%s: the late USD rate pass wrote %d rates, want its batch of at most 1,000", state.label, wrote)
		}
	}
	mustExec(t, f.db, `INSERT INTO transaction_usd_rates (chain_transaction_id, chain_asset_id, usd_rate, rated_at)
		SELECT DISTINCT event.chain_transaction_id, effect.chain_asset_id, 1.0002, now()
		  FROM chain_effects AS effect JOIN chain_events AS event ON event.id = effect.event_id
		  JOIN chain_transactions AS confirmed ON confirmed.id = event.chain_transaction_id AND confirmed.state = 'confirmed'
		ON CONFLICT DO NOTHING`)
	for _, state := range []struct{ label, sql string }{
		{"every one priced, no statistics", clearStatistics}, {"every one priced, fresh statistics", "VACUUM ANALYZE"},
	} {
		mustExec(t, f.db, state.sql)
		if wrote := lateUSDRatePass(t, f, state.label); wrote != 0 {
			t.Errorf("%s: the late USD rate pass wrote %d rates, want none", state.label, wrote)
		}
	}
}

// A late USD rate pass leaves at least half of its minute to the rest of the database.
const lateUSDRatePassBudget = 30 * time.Second

// One late USD rate pass at a fresh price of the fixture's coin, as the rates task runs it, as the runtime role.
// Returns the rates it wrote.
func lateUSDRatePass(t *testing.T, f *paymentFixture, label string) int64 {
	t.Helper()
	price := decimal.RequireFromString("1.0002")
	fresh := []rates.Rate{{CoinCode: f.coinCode, Price: &price, Status: "fresh"}}
	kept := func() (count int64) {
		if err := f.db.Raw(`SELECT count(*) FROM transaction_usd_rates`).Row().Scan(&count); err != nil {
			t.Fatal(err)
		}
		return count
	}
	before := kept()
	var elapsed time.Duration
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		// The task's own timeout.
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		started := time.Now()
		if err := confirmationworker.FillLateUSDRates(ctx, runtime, fresh, []uuid.UUID{f.blockchainID}); err != nil {
			t.Fatalf("%s: the late USD rate pass: %v", label, err)
		}
		elapsed = time.Since(started)
	})
	wrote := kept() - before
	t.Logf("%s: the late USD rate pass took %s and wrote %d rates", label, elapsed.Round(time.Millisecond), wrote)
	if elapsed > lateUSDRatePassBudget {
		t.Errorf("%s: the late USD rate pass took %s, past its %s", label, elapsed, lateUSDRatePassBudget)
	}
	return wrote
}
