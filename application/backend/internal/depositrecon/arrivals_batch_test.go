package depositrecon

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const strangerAddress = "0x5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e5e"

// An amount of an asset at an address.
type leg struct {
	asset           uuid.UUID
	address, amount string
}

// One payment at position, its legs in one event: confirmed, or still detected. sender "" records none. Returns the
// payment and its effects, in leg order.
func (f *fixture) payment(t *testing.T, position int64, sender string, confirmed bool, legs ...leg) (uuid.UUID, []uuid.UUID) {
	t.Helper()
	txID, eventID := f.transactionIn(t, f.db, position, confirmed)
	testutil.MustExec(t, f.db, `UPDATE chain_transactions SET sender_address = NULLIF(?, '') WHERE id = ?`, sender, txID)
	effects := make([]uuid.UUID, len(legs))
	for index, leg := range legs {
		effects[index] = uuid.New()
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_effects (
				id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?::numeric, ?, 'balance_delta')`,
			effects[index], f.network, eventID, fmt.Sprintf("leg:%d", index), index, leg.asset,
			strings.ToLower(leg.address), leg.amount, leg.amount)
	}
	return txID, effects
}

// Each wallet and asset's open incident amount, "0" for none, and what unrequested_arrivals counts undecided there.
func (f *fixture) arrivalTotals(t *testing.T, pairs []Pair) (incidents, view []string) {
	t.Helper()
	for _, pair := range pairs {
		var open, counted string
		if err := f.db.Raw(`
			SELECT COALESCE((SELECT trim_scale(amount)::text FROM unrequested_arrival_incidents
			                  WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'open'), '0'),
			       (SELECT trim_scale(counts.arrived - counts.dismissed)::text
			          FROM (SELECT ?::uuid AS deposit_wallet_id, ?::uuid AS chain_asset_id) AS incident
			         CROSS JOIN LATERAL (`+ArrivalCounts+`) AS counts)`,
			pair.DepositWalletID, pair.ChainAssetID, pair.DepositWalletID, pair.ChainAssetID).Row().
			Scan(&open, &counted); err != nil {
			t.Fatal(err)
		}
		incidents, view = append(incidents, open), append(view, counted)
	}
	return incidents, view
}

// The runtime role follows every pair in one call.
func (f *fixture) follow(t *testing.T, pairs []Pair) {
	t.Helper()
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Transaction(func(tx *gorm.DB) error { return FollowArrivals(tx, pairs...) }); err != nil {
			t.Fatalf("follow: %v", err)
		}
	})
}

// One call following many wallets holds each at what unrequested_arrivals counts undecided there: a stranger's
// payments, less a dismissal; never our own spends, by sender, by a debit with no sender, or by an own address's net
// debit; nothing unconfirmed or orphaned; each asset apart. The raise pass then finds nothing stale.
func TestFollowingManyWalletsAtOnceCountsWhatTheViewCounts(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 20)
	wallets := []uuid.UUID{f.deposit}
	addresses := []string{depositAddress}
	for index := 2; index <= 7; index++ {
		address := fmt.Sprintf("0x%040x", 0xab00+index)
		wallets, addresses = append(wallets, f.addDepositWallet(t, address, "completed")), append(addresses, address)
	}
	other := f.addToken(t, "active", false)
	f.payment(t, 1, strangerAddress, true, leg{f.native, strangerAddress, "-1.5"}, leg{f.native, addresses[0], "1.5"})
	f.payment(t, 2, treasuryAddress, true, leg{f.native, treasuryAddress, "-0.01"}, leg{f.native, addresses[0], "0.01"})
	f.payment(t, 3, strangerAddress, true, leg{f.token, addresses[0], "9"})
	_, dismissed := f.payment(t, 4, strangerAddress, true, leg{f.native, addresses[1], "2"})
	f.payment(t, 5, strangerAddress, true, leg{f.native, addresses[1], "3"})
	f.payment(t, 6, strings.ToLower(treasuryAddress), true, leg{f.native, addresses[1], "0.5"})
	f.payment(t, 7, "", true, leg{f.native, treasuryAddress, "-4"}, leg{f.native, addresses[2], "4"})
	f.payment(t, 8, strangerAddress, true, leg{f.native, addresses[0], "-1"}, leg{f.native, addresses[3], "1"})
	f.payment(t, 9, strangerAddress, false, leg{f.native, addresses[4], "5"})
	orphaned, _ := f.payment(t, 10, strangerAddress, true, leg{f.native, addresses[5], "6"})
	testutil.MustExec(t, f.db, `UPDATE chain_events SET status = 'orphaned' WHERE chain_transaction_id = ?`, orphaned)
	f.payment(t, 11, strangerAddress, true, leg{f.native, addresses[6], "7"}, leg{other, addresses[6], "70"})

	var pairs []Pair
	for _, wallet := range wallets {
		pairs = append(pairs, Pair{DepositWalletID: wallet, ChainAssetID: f.native})
	}
	pairs = append(pairs, Pair{DepositWalletID: wallets[0], ChainAssetID: f.token},
		Pair{DepositWalletID: wallets[6], ChainAssetID: other})
	f.follow(t, pairs)
	var incident uuid.UUID
	if err := f.db.Raw(`SELECT id FROM unrequested_arrival_incidents WHERE deposit_wallet_id = ? AND status = 'open'`,
		wallets[1]).Row().Scan(&incident); err != nil {
		t.Fatalf("premise: the second wallet's open incident: %v", err)
	}
	testutil.MustExec(t, f.db, `INSERT INTO unrequested_arrival_dismissals (chain_effect_id, incident_id) VALUES (?, ?)`,
		dismissed[0], incident)
	f.follow(t, pairs)

	incidents, view := f.arrivalTotals(t, pairs)
	want := []string{"1.5", "3", "0", "0", "0", "0", "7", "0", "70"}
	if strings.Join(incidents, " ") != strings.Join(want, " ") || strings.Join(view, " ") != strings.Join(want, " ") {
		t.Fatalf("open incidents %v and unrequested_arrivals %v, want both %v", incidents, view, want)
	}
	var stale []Pair
	if err := f.db.Raw(staleArrivalsSQL, f.network, f.network).Scan(&stale).Error; err != nil {
		t.Fatal(err)
	}
	if len(stale) != 0 {
		t.Fatalf("the raise pass finds %+v stale after the follow", stale)
	}
}

// One outside payment of an asset nobody asked for, to 10,000 deposit addresses: the raise pass opens each its
// incident inside its one-minute cycle, then finds nothing left to raise.
func TestTheRaisePassOpensTenThousandIncidentsOfOnePaymentInsideItsCycle(t *testing.T) {
	testutil.Budget(t)
	requireRaisePassOpensAnIncidentEach(t, 10_000, "0.01")
}

// The per-commit twin: 2,500 addresses still cross the raise pass's chunk twice.
func TestTheRaisePassOpensAnIncidentForEachAddressOfOnePayment(t *testing.T) {
	requireRaisePassOpensAnIncidentEach(t, 2_500, "0.0025")
}

func requireRaisePassOpensAnIncidentEach(t *testing.T, addresses int64, total string) {
	t.Helper()
	f := seed(t)
	f.scanThrough(t, 20)
	f.addQuietWallets(t, int(addresses-1))
	testutil.MustExec(t, f.db, `ANALYZE`)
	_, eventID := f.transactionIn(t, f.db, 12, true)
	testutil.MustExec(t, f.db, `
		INSERT INTO chain_effects (
			id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind
		) SELECT gen_random_uuid(), ?, ?, 'dust:' || paid.n || ':' || side.leg, 2 * paid.n + side.leg, ?,
		         CASE side.leg WHEN 0 THEN lower(paid.address) ELSE ? END,
		         CASE side.leg WHEN 0 THEN 0.000001 ELSE -0.000001 END, '1', 'balance_delta'
		    FROM (SELECT address, row_number() OVER (ORDER BY id) AS n FROM deposit_wallets
		           WHERE blockchain_id = ?) AS paid
		   CROSS JOIN (VALUES (0), (1)) AS side(leg)`, f.network, eventID, f.native, strangerAddress, f.network)

	raise := func() {
		t.Helper()
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			ctx, cancel := context.WithTimeout(context.Background(), interval)
			defer cancel()
			if err := RaiseArrivals(ctx, runtime, f.network); err != nil {
				t.Fatalf("the raise pass, inside its %s cycle: %v", interval, err)
			}
		})
	}
	raise()
	var opened struct {
		Count int64
		Total string
	}
	if err := f.db.Raw(`SELECT count(*) AS count, trim_scale(sum(amount))::text AS total
		FROM unrequested_arrival_incidents WHERE status = 'open' AND chain_asset_id = ?`, f.native).
		Scan(&opened).Error; err != nil {
		t.Fatal(err)
	}
	if opened.Count != addresses || opened.Total != total {
		t.Fatalf("the raise opened %+v, want %d incidents holding 0.000001 each", opened, addresses)
	}
	raise()
	var stale []Pair
	if err := f.db.Raw(staleArrivalsSQL, f.network, f.network).Scan(&stale).Error; err != nil {
		t.Fatal(err)
	}
	if len(stale) != 0 {
		t.Fatalf("%d pairs stale after the raise", len(stale))
	}
}
