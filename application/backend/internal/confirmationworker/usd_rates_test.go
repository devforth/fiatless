package confirmationworker

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/rates"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The reader for the rest of the test; the rate reader is the process's, so these tests never run in parallel.
func readUSDRatesFor(t *testing.T, read USDRateReader) {
	t.Helper()
	ReadUSDRatesWith(read)
	t.Cleanup(func() { ReadUSDRatesWith(nil) })
}

// A reader of one rate for the network's coin, its status and expiry as given, beside another coin's.
func oneUSDRate(n *detectedNetwork, status string, expires time.Duration) USDRateReader {
	price, other := decimal.RequireFromString("1234.5"), decimal.NewFromInt(7)
	return func(context.Context) ([]rates.Rate, error) {
		at := time.Now().Add(expires)
		return []rates.Rate{{CoinCode: "another coin", Price: &other, Status: status, ExpiresAt: &at},
			{CoinCode: n.name + "-" + n.blockchainID.String()[:8], Price: &price, Status: status, ExpiresAt: &at}}, nil
	}
}

// "kept/credit/amount": the rate kept for the transaction's asset, then getTransaction's in its credit and its amount;
// each "" for none.
func keptUSDRates(t *testing.T, db *gorm.DB, transactionID, assetID uuid.UUID) string {
	t.Helper()
	var kept string
	if err := db.Raw(`SELECT COALESCE((SELECT trim_scale(usd_rate)::text FROM transaction_usd_rates
		WHERE chain_transaction_id = ? AND chain_asset_id = ?), '')`, transactionID, assetID).Scan(&kept).Error; err != nil {
		t.Fatal(err)
	}
	record, err := repositoriesStore(t, db).GetTransaction(t.Context(), transactionID)
	if err != nil || len(record.Credits) != 1 || len(record.Amounts) != 1 {
		t.Fatalf("getTransaction = %+v (err %v), want one credit and one amount", record, err)
	}
	shown := []string{kept}
	for _, rate := range []*ledger.ExactAmount{record.Credits[0].USDRate, record.Amounts[0].USDRate} {
		if rate == nil {
			shown = append(shown, "")
		} else {
			shown = append(shown, rate.String())
		}
	}
	return strings.Join(shown, "/")
}

// A payment keeps the fresh USD rate of each asset it moved as its confirmation commits, and getTransaction shows it
// beside the asset's amount and credit while the payment is confirmed. Pending again after a reorganisation, it shows
// none; confirmed again with no rate to read, it keeps none.
func TestAConfirmationKeepsTheFreshUSDRateOfWhatItMoved(t *testing.T) {
	// Not parallel: the rate reader is the process's.
	n := seedDetectedNetwork(t, detectedFamilies(t)[0], 3)
	readUSDRatesFor(t, oneUSDRate(n, "fresh", time.Minute))
	hash := "0x" + strings.Repeat("e1", 32)
	transactionID := n.pay(t, hash, 100)
	for _, step := range []struct {
		name    string
		through int64
		want    string
	}{
		{"pending", 100, "//"},
		{"confirmed", 102, "1234.5/1234.5/1234.5"},
	} {
		n.check(t, step.through)
		if got := keptUSDRates(t, n.db, transactionID, n.native); got != step.want {
			t.Fatalf("%s: the payment keeps and shows %q, want %q", step.name, got, step.want)
		}
	}

	readUSDRatesFor(t, func(context.Context) ([]rates.Rate, error) { return nil, errors.New("the rates store is down") })
	revertThroughTheScanner(t, lateLinkFixture{db: n.db, transactionID: transactionID})
	mustExec(t, n.db, `UPDATE chain_blocks SET status = 'orphaned' WHERE id = ?`, n.blocks[100])
	if again := n.pay(t, hash, 103); again != transactionID {
		t.Fatalf("the re-inclusion wrote transaction %s, want %s", again, transactionID)
	}
	for _, step := range []struct {
		name    string
		through int64
		want    string
	}{
		{"pending again", 103, "1234.5//"},
		{"confirmed again", 105, "//"},
	} {
		n.check(t, step.through)
		if got := keptUSDRates(t, n.db, transactionID, n.native); got != step.want {
			t.Fatalf("%s: the payment keeps and shows %q, want %q", step.name, got, step.want)
		}
	}

	// A run that is over keeps the rate of what it confirmed, and one read serves the confirmations of ten seconds.
	reads, fresh := 0, oneUSDRate(n, "fresh", time.Minute)
	readUSDRatesFor(t, func(ctx context.Context) ([]rates.Rate, error) { reads++; return fresh(ctx) })
	processor, err := NewProcessor(n.db, "rates-of-a-run-that-is-over")
	if err != nil {
		t.Fatal(err)
	}
	over, end := context.WithCancel(t.Context())
	end()
	for range 2 {
		processor.keepUSDRates(over, transactionID)
	}
	if got := keptUSDRates(t, n.db, transactionID, n.native); got != "1234.5/1234.5/1234.5" || reads != 1 {
		t.Fatalf("a run that is over keeps and shows %q after %d reads, want the rate after one", got, reads)
	}
}

// A transaction that confirmed while no rate was fresh takes the first fresh one within a day of its confirmation, with
// when it was taken; a day past it stays unpriced, and neither a rate its confirmation kept nor a late one is replaced.
func TestALateFreshRatePricesOnlyATransactionConfirmedWithinADayWithoutOne(t *testing.T) {
	// Not parallel: the rate reader is the process's.
	n := seedDetectedNetwork(t, detectedFamilies(t)[0], 1)
	readUSDRatesFor(t, oneUSDRate(n, "stale", time.Minute))
	recent := n.pay(t, "0x"+strings.Repeat("f1", 32), 100)
	old := n.pay(t, "0x"+strings.Repeat("f2", 32), 100)
	n.check(t, 100)
	readUSDRatesFor(t, oneUSDRate(n, "fresh", time.Minute))
	kept := n.pay(t, "0x"+strings.Repeat("f3", 32), 101)
	n.check(t, 101)
	confirmedAgo := func(id uuid.UUID, hours int) {
		testutil.WithTriggersDisabled(t, n.db, "chain_transactions", func(tx *gorm.DB) {
			mustExec(t, tx, `UPDATE chain_transactions
				SET created_at = now() - make_interval(hours => ? + 1), confirmed_at = now() - make_interval(hours => ?)
				WHERE id = ?`, hours, hours, id)
		})
	}
	confirmedAgo(recent, 23)
	confirmedAgo(old, 25)
	confirmedAgo(kept, 1)
	rated := func(id uuid.UUID) string {
		var row string
		if err := n.db.Raw(`SELECT COALESCE((SELECT trim_scale(usd_rate)::text || ' ' || rated_at::text
			FROM transaction_usd_rates WHERE chain_transaction_id = ? AND chain_asset_id = ?), '')`, id, n.native).
			Scan(&row).Error; err != nil {
			t.Fatal(err)
		}
		return row
	}
	keptBefore := rated(kept)
	if !strings.HasPrefix(keptBefore, "1234.5 ") || rated(recent) != "" || rated(old) != "" {
		t.Fatalf("before the fill: kept %q, recent %q, old %q", keptBefore, rated(recent), rated(old))
	}

	coin := n.name + "-" + n.blockchainID.String()[:8]
	network, status := n.blockchainID, "stale"
	fill := func(coin, price string) {
		at := decimal.RequireFromString(price)
		fresh := []rates.Rate{{CoinCode: coin, Price: &at, Status: status}}
		testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			if err := FillLateUSDRates(t.Context(), runtime, fresh, []uuid.UUID{network}); err != nil {
				t.Fatal(err)
			}
		})
	}
	if fill(coin, "9"); rated(recent) != "" {
		t.Fatalf("a stale rate priced the payment at %q, want it to wait for a fresh one", rated(recent))
	}
	status, network = "fresh", uuid.New()
	if fill(coin, "8"); rated(recent) != "" {
		t.Fatalf("another network's fill priced the payment at %q", rated(recent))
	}
	network = n.blockchainID
	var before, after time.Time
	if err := n.db.Raw(`SELECT clock_timestamp()`).Scan(&before).Error; err != nil {
		t.Fatal(err)
	}
	if fill("another coin", "7"); rated(recent) != "" {
		t.Fatalf("another coin's rate priced the payment at %q", rated(recent))
	}
	fill(coin, "2000")
	if err := n.db.Raw(`SELECT clock_timestamp()`).Scan(&after).Error; err != nil {
		t.Fatal(err)
	}
	var takenAt time.Time
	if err := n.db.Raw(`SELECT rated_at FROM transaction_usd_rates WHERE chain_transaction_id = ?`, recent).
		Scan(&takenAt).Error; err != nil {
		t.Fatal(err)
	}
	if got := rated(recent); !strings.HasPrefix(got, "2000 ") || takenAt.Before(before) || takenAt.After(after) {
		t.Errorf("a day-old payment took %q (taken %s), want the fresh 2000 taken between %s and %s", got, takenAt,
			before, after)
	}
	if got := rated(old); got != "" {
		t.Errorf("a payment confirmed 25 hours ago took %q, want its price unknown", got)
	}
	if got := rated(kept); got != keptBefore {
		t.Errorf("the rate its confirmation kept became %q, want %q", got, keptBefore)
	}
	late := rated(recent)
	fill(coin, "3000")
	if got := rated(recent); got != late {
		t.Errorf("a later fresh rate replaced the late one: %q, want %q", got, late)
	}
}

// A pass writes at most its batch; a backlog fills over the next passes, a minute apart.
func TestALateUSDRatePassWritesAtMostItsBatch(t *testing.T) {
	// Not parallel: the rate reader is the process's.
	n := seedDetectedNetwork(t, detectedFamilies(t)[0], 1)
	readUSDRatesFor(t, oneUSDRate(n, "stale", time.Minute))
	seed := n.pay(t, "0x"+strings.Repeat("f4", 32), 100)
	n.check(t, 100)
	// A batch more confirmed transactions without a rate, each the outsider's side of the seed's transfer.
	testutil.WithTriggersDisabled(t, n.db, "chain_transactions", func(tx *gorm.DB) {
		testutil.WithTriggersDisabled(t, tx, "chain_events", func(tx *gorm.DB) {
			testutil.WithTriggersDisabled(t, tx, "chain_effects", func(tx *gorm.DB) {
				mustExec(t, tx, `
					WITH copied AS (
					    INSERT INTO chain_transactions
					    SELECT (jsonb_populate_record(seed, jsonb_build_object('id', gen_random_uuid(),
					               'tx_hash', '0x' || lpad(to_hex(copy), 64, '0')))).*
					      FROM chain_transactions AS seed, generate_series(1, ?) AS copy WHERE seed.id = ?
					    RETURNING id, tx_hash
					), events AS (
					    INSERT INTO chain_events
					    SELECT (jsonb_populate_record(event, jsonb_build_object('id', gen_random_uuid(),
					               'chain_transaction_id', copied.id, 'event_key', copied.tx_hash || ':0',
					               'tx_id', copied.tx_hash))).*
					      FROM copied, chain_events AS event WHERE event.chain_transaction_id = ?
					    RETURNING id
					)
					INSERT INTO chain_effects
					SELECT (jsonb_populate_record(effect, jsonb_build_object('id', gen_random_uuid(),
					           'event_id', events.id))).*
					  FROM events, chain_effects AS effect JOIN chain_events AS seeded ON seeded.id = effect.event_id
					 WHERE seeded.chain_transaction_id = ? AND effect.effect_index = 1`,
					lateRateBatch, seed, seed, seed)
			})
		})
	})
	price := decimal.RequireFromString("2000")
	fresh := []rates.Rate{{CoinCode: n.name + "-" + n.blockchainID.String()[:8], Price: &price, Status: "fresh"}}
	for pass, want := range []int64{lateRateBatch, lateRateBatch + 1} {
		testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			if err := FillLateUSDRates(t.Context(), runtime, fresh, []uuid.UUID{n.blockchainID}); err != nil {
				t.Fatal(err)
			}
		})
		var priced int64
		if err := n.db.Raw(`SELECT count(*) FROM transaction_usd_rates WHERE chain_asset_id = ?`, n.native).
			Scan(&priced).Error; err != nil {
			t.Fatal(err)
		}
		if priced != want {
			t.Fatalf("after pass %d, %d transactions are priced; want %d", pass+1, priced, want)
		}
	}
}

// Only a fresh rate is kept: one source alone, or one whose freshness ran out, keeps none.
func TestAConfirmationKeepsNoUSDRateThatIsNotFresh(t *testing.T) {
	// Not parallel: the rate reader is the process's.
	for _, tc := range []struct {
		name, status string
		expires      time.Duration
	}{
		{"one source only", "degraded", time.Minute},
		{"fresh once, expired now", "fresh", -time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n := seedDetectedNetwork(t, detectedFamilies(t)[0], 1)
			readUSDRatesFor(t, oneUSDRate(n, tc.status, tc.expires))
			transactionID := n.pay(t, "0x"+strings.Repeat("e3", 32), 100)
			n.check(t, 100)
			if got := keptUSDRates(t, n.db, transactionID, n.native); got != "//" {
				t.Fatalf("the payment keeps and shows %q, want no rate", got)
			}
		})
	}
}

// A failing or slow rate read neither fails, holds nor delays a confirmation. The read starts once the confirming
// transaction committed and released its locks, gives up after usdRateTimeout, and the payment keeps no rate.
func TestNoUSDRateReadFailsHoldsOrDelaysAConfirmation(t *testing.T) {
	// Not parallel: the rate reader is the process's.
	for _, slow := range []bool{false, true} {
		t.Run(map[bool]string{false: "failing", true: "slow"}[slow], func(t *testing.T) {
			n := seedDetectedNetwork(t, detectedFamilies(t)[0], 1)
			var seen string
			readUSDRatesFor(t, func(ctx context.Context) ([]rates.Rate, error) {
				// What another session sees of the payment while the read runs: confirmed, and free to lock.
				var state string
				err := n.db.Raw(`SELECT state FROM chain_transactions WHERE blockchain_id = ? FOR UPDATE NOWAIT`,
					n.blockchainID).Scan(&state).Error
				seen = fmt.Sprintf("%s %v", state, err)
				if !slow {
					return nil, errors.New("the rates store is down")
				}
				select {
				case <-ctx.Done():
				case <-time.After(10 * usdRateTimeout):
				}
				return nil, ctx.Err()
			})
			transactionID := n.pay(t, "0x"+strings.Repeat("e2", 32), 100)
			started := time.Now()
			n.check(t, 100)
			if elapsed := time.Since(started); seen != "confirmed <nil>" || elapsed > usdRateTimeout+5*time.Second {
				t.Fatalf("the read saw the payment as %q and the confirmation took %s; want it confirmed and unlocked, "+
					"and done within 5s past the read's bound", seen, elapsed)
			}
			if got := keptUSDRates(t, n.db, transactionID, n.native); got != "//" {
				t.Fatalf("the payment keeps and shows %q, want no rate", got)
			}
		})
	}
}
