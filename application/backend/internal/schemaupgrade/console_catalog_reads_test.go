package schemaupgrade

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/rates"
	"fiatless/internal/testutil"
)

// The Assets and Prices pages' reads (migration 162), as the console's role runs them on a real schema.

// Each asset of this mode's networks, its state and capabilities; sweeping only while the network's auto sweep is on.
func TestTheConsoleListsEveryAssetsDeploymentsAsItsOwnRole(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TConsoleCatalogTreasury0000000001")
	token := f.tokenCoin(t, "USDC")
	mustExec(t, f.db, `
		INSERT INTO chain_asset_states (chain_asset_id, blockchain_id, state, reason_code, allowlist_revision)
		SELECT ?, blockchain_id, 'pending_validation', 'admitted_pending_validation', allowlist_revision
		  FROM chain_asset_states WHERE chain_asset_id = ?`, token, f.assetID)
	mustExec(t, f.db, `
		INSERT INTO chain_sweep_policies (chain_asset_id, blockchain_id, minimum_sweep_amount, created_by, change_reason)
		VALUES (?, ?, 1, 'ops@example.com', 'sweep the native coin')`, f.assetID, f.blockchainID)
	mainnetNetwork, mainnetAsset := catalogNetwork(t, f.db, "MAINNET")
	deployments := consoleSQL(t, "api/catalog.ts", "DEPLOYMENTS_SQL")

	read := func(mainnet bool) map[uuid.UUID]map[string]any {
		got := map[uuid.UUID]map[string]any{}
		for _, row := range caseRead(t, f.db, deployments, mainnet) {
			if row["network_id"] == f.blockchainID.String() || row["network_id"] == mainnetNetwork.String() {
				got[uuid.MustParse(fmt.Sprint(row["id"]))] = row
			}
		}
		return got
	}
	rows := read(false)
	if len(rows) != 2 {
		t.Fatalf("testnet deployments = %v, want the native coin and the admitted token", rows)
	}
	native, admitted := rows[f.assetID], rows[token]
	for name, want := range map[string]any{
		"standard": "native", "state": "active", "deposit": true, "withdraw": true, "sweep": true, "network": "testnet",
		"chain_code": "bvc-" + f.blockchainID.String()[:8], "network_name": "Balance view test",
	} {
		if native[name] != want {
			t.Errorf("native %s = %v, want %v", name, native[name], want)
		}
	}
	for name, want := range map[string]any{"standard": "tron_trc20", "state": "pending_validation", "deposit": false, "withdraw": false, "sweep": false} {
		if admitted[name] != want {
			t.Errorf("admitted token %s = %v, want %v", name, admitted[name], want)
		}
	}
	if fmt.Sprint(admitted["decimals"]) != "6" || fmt.Sprint(admitted["identity"]) == "" {
		t.Errorf("admitted token decimals %v identity %v", admitted["decimals"], admitted["identity"])
	}
	if columns := columnsOf(caseRead(t, f.db, deployments, false)); !slices.Equal(columns, []string{"chain_code", "coin_id",
		"decimals", "deposit", "id", "identity", "network", "network_id", "network_name", "standard", "state", "sweep",
		"withdraw"}) {
		t.Errorf("columns = %v", columns)
	}

	// MONEY-1: the policy row switched off is the asset's sweeping off.
	mustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = false WHERE chain_asset_id = ?`, f.assetID)
	if read(false)[f.assetID]["sweep"] != false {
		t.Error("an asset whose policy row is off still sweeps")
	}
	mustExec(t, f.db, `UPDATE chain_sweep_policies SET enabled = true WHERE chain_asset_id = ?`, f.assetID)

	// A person turned auto sweep off: the asset keeps its minimum and stops sweeping.
	mustExec(t, f.db, `
		INSERT INTO chain_sweep_switches (blockchain_id, enabled, changed_by, change_reason)
		VALUES (?, false, 'ops@example.com', 'paused for the audit')`, f.blockchainID)
	if read(false)[f.assetID]["sweep"] != false {
		t.Error("an asset sweeps on a network whose auto sweep is off")
	}

	// The other mode's networks are records only.
	if got := read(true); len(got) != 1 || got[mainnetAsset] == nil {
		t.Errorf("mainnet reads %v, want only the mainnet network's native coin", got)
	}
	if _, listed := read(false)[mainnetAsset]; listed {
		t.Error("a testnet console lists a mainnet network's asset")
	}
	// MONEY-1: Bitcoin keeps its native minimum in its own setting, so its active native sweeps with no policy row.
	if read(true)[mainnetAsset]["sweep"] != false {
		t.Error("an asset with no policy row sweeps")
	}
	// A chain's code is fixed once written; the fixture's chain stands in for Bitcoin's.
	testutil.WithTriggersDisabled(t, f.db, "chains", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE chains SET code = 'bitcoin' WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)`,
			mainnetNetwork)
	})
	if read(true)[mainnetAsset]["sweep"] != true {
		t.Error("Bitcoin's active native does not sweep by its own minimum")
	}
	// Provisioned but not composed here (no runtime raised the chain), as a test or the review harness leaves it.
	mustExec(t, f.db, `UPDATE chains SET is_active = false WHERE id = (SELECT chain_id FROM blockchains WHERE id = ?)`,
		mainnetNetwork)
	if got := read(true); len(got) != 1 {
		t.Errorf("a provisioned network whose chain no runtime raised lists %v, want its native coin", got)
	}

	if rows := caseRead(t, f.db, consoleSQL(t, "api/catalog.ts", "COINS_SQL")); len(rows) == 0 ||
		!slices.Equal(columnsOf(rows), []string{"code", "id", "name", "symbol"}) {
		t.Errorf("coins = %v", rows)
	}
}

// The console lists exactly the pairs the backend's rate store decides on, with its enabled flags, and only the
// observation the store would count: never one for an old instrument or one two coins share.
func TestTheConsoleReadsEachPriceSourceAsTheRateStoreDoes(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	suffix := uuid.NewString()[:8]
	coin := func(code, sources string) uuid.UUID {
		id := uuid.New()
		mustExec(t, db, `INSERT INTO coins (id, code, name, symbol, meta) VALUES (?, ?, ?, ?, ?::jsonb)`,
			id, code+"-"+suffix, code+" coin", code, `{"rate_sources": `+sources+`}`)
		return id
	}
	btc := coin("btc", `{"kraken": "XXBTZUSD", "gemini": "btcusd", "bitstamp": "btcusd2", "bitfinex": "  ", "yahoo": "BTC-USD"}`)
	twin := coin("wbtc", `{"bitstamp": "btcusd2"}`)
	coin("none", `"not a map"`)
	for _, provider := range []string{"kraken", "gemini", "bitstamp"} {
		mustExec(t, db, `
			INSERT INTO market_rate_provider_polls (provider, fence, next_poll_at, last_attempt_at)
			VALUES (?, 1, now() + CASE WHEN ? = 'gemini' THEN interval '-10 minutes' ELSE interval '1 minute' END,
			        now() - interval '20 minutes')`, provider, provider)
	}
	observe := func(coinID uuid.UUID, provider, instrument, price string) {
		mustExec(t, db, `
			INSERT INTO market_rate_observations (coin_id, provider, quote_currency, instrument, price, source_updated_at,
			                                      received_at)
			VALUES (?, ?, 'USD', ?, ?::numeric, now() - interval '30 seconds', now() - interval '29 seconds')`,
			coinID, provider, instrument, price)
	}
	observe(btc, "kraken", "XXBTZUSD", "96004.500000000000000001")
	observe(btc, "gemini", "btcusd-old", "1")
	observe(btc, "bitstamp", "btcusd2", "96000")
	observe(twin, "bitstamp", "btcusd2", "96000")
	mustExec(t, db, `
		INSERT INTO market_rate_source_states (coin_id, provider, enabled, reason, peer_count, observed_price, peer_median,
		                                       deviation_bps, changed_by, recovering_since)
		VALUES (?, 'kraken', false, 'outlier', 3, 98000, 96004.5, 204, 'collector', now() - interval '10 minutes')`, btc)

	pairs := caseRead(t, db, consoleSQL(t, "api/catalog.ts", "RATE_SOURCES_SQL"), "{kraken,bitfinex,bitstamp,gemini,btse}")
	got := map[string]map[string]any{}
	for _, row := range pairs {
		got[fmt.Sprint(row["coin_code"], "/", row["provider"])] = row
	}

	states, err := mustRateStore(t, db).SourceStates(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var want []string
	for _, state := range states {
		if state.CoinCode == "btc-"+suffix || state.CoinCode == "wbtc-"+suffix || state.CoinCode == "none-"+suffix {
			key := state.CoinCode + "/" + state.Provider
			want = append(want, key)
			if row := got[key]; row == nil || row["enabled"] != state.Enabled {
				t.Errorf("%s: the console read %v, the rate store enabled = %v", key, row, state.Enabled)
			}
		}
	}
	var listed []string
	for key := range got {
		if strings.Contains(key, "-"+suffix+"/") {
			listed = append(listed, key)
		}
	}
	sort.Strings(want)
	sort.Strings(listed)
	if !slices.Equal(listed, want) || len(want) != 4 {
		t.Fatalf("console pairs %v, rate store pairs %v", listed, want)
	}

	// The store counts the same evidence: the mapped instrument's observation, and none an instrument two coins share.
	counted, err := mustRateStore(t, db).List(context.Background(), []string{"btc-" + suffix, "wbtc-" + suffix},
		rates.DefaultPolicy())
	if err != nil {
		t.Fatal(err)
	}
	observed := map[string]string{}
	for _, rate := range counted {
		for _, observation := range rate.Observations {
			observed[rate.CoinCode+"/"+observation.Provider] = observation.Price.String()
		}
	}
	for key, row := range got {
		if row["price"] != nil && observed[key] == "" {
			t.Errorf("%s: the console shows %v, which the rate store does not count", key, row["price"])
		}
	}
	for key, price := range observed {
		if got[key]["price"] != price {
			t.Errorf("%s: the rate store counts %s, the console shows %v", key, price, got[key]["price"])
		}
	}
	kraken := got["btc-"+suffix+"/kraken"]
	for name, want := range map[string]any{
		"instrument": "XXBTZUSD", "enabled": false, "reason": "outlier", "observed_price": "98000",
		"peer_median": "96004.5", "peer_count": int32(3), "deviation_bps": int32(204), "changed_by": "collector",
		"price": "96004.500000000000000001",
	} {
		if fmt.Sprint(kraken[name]) != fmt.Sprint(want) {
			t.Errorf("btc/kraken %s = %v, want %v", name, kraken[name], want)
		}
	}
	// The Prices page says when a suspended source returns.
	if kraken["recovering_since"] == nil {
		t.Errorf("btc/kraken recovering_since did not reach the console: %v", kraken)
	}
	if got["btc-"+suffix+"/gemini"]["price"] != nil || got["btc-"+suffix+"/bitstamp"]["price"] != nil {
		t.Errorf("an old instrument's or a shared instrument's price reached the console: %v", got)
	}

	polls := map[string]any{}
	for _, row := range caseRead(t, db, consoleSQL(t, "api/catalog.ts", "RATE_PROVIDERS_SQL")) {
		polls[fmt.Sprint(row["provider"])] = row["polling"]
	}
	if polls["kraken"] != true || polls["bitstamp"] != true || polls["gemini"] != false {
		t.Errorf("polling = %v: a provider due ten minutes ago is not being polled", polls)
	}
}

// Another network in the same database, provisioned with its native coin, in the given mode.
func catalogNetwork(t *testing.T, db *gorm.DB, network string) (uuid.UUID, uuid.UUID) {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	mustExec(t, db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Catalog Coin', 'CAT')`,
		coinID, "cat-"+suffix)
	mustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Catalog Chain', 'CAT', ?, true)`,
		chainID, "cat-"+suffix, coinID)
	mustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Catalog test', 'CAT', ?)`,
		blockchainID, chainID, network)
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "1c0ffee0",
		NativeDecimals: 6, RequiredConfirmations: requiredConfirmations,
		ProvisioningReason: "console catalog read test", VerificationSource: "test",
	}}, "console-catalog-read-test"); err != nil {
		t.Fatalf("provision the %s network: %v", network, err)
	}
	var assetID uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`, blockchainID).
		Row().Scan(&assetID); err != nil {
		t.Fatal(err)
	}
	return blockchainID, assetID
}

func mustRateStore(t *testing.T, db *gorm.DB) *rates.Store {
	t.Helper()
	store, err := rates.NewStore(db)
	if err != nil {
		t.Fatal(err)
	}
	return store
}
