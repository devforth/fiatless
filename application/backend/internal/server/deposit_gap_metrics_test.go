package server

import (
	"context"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The balance check due longest is served by network and aged to the scrape between reads; a network whose checks
// all wait their time reads 0 however old the read.
func TestMetricsServeTheOldestDueBalanceCheckAgedBetweenReads(t *testing.T) {
	ownerDB := testutil.NewPostgresDB(t)
	network := seedHaltedCheckpoint(t, ownerDB)
	native := provisioning.DeriveCanonicalAssetID(network, "native")
	meta, wallet := uuid.New(), uuid.New()
	testutil.SeedCustodyRoot(t, ownerDB, meta, network, "TTreasury")
	mustSeed(t, ownerDB, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, 'TDeposit0', ?, 1, 'm/44h/195h/0h/0/1', now(), now())`, wallet, meta)
	mustSeed(t, ownerDB, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by,
			history_sync_status, history_sync_completed_at
		) VALUES (?, ?, ?, 'customer-0', 'default', 'TDeposit0', 'active', 'metrics test', 'completed', now())`,
		wallet, network, wallet)
	// Its native asset compared 25 hours ago: due its daily read an hour ago.
	mustSeed(t, ownerDB, `
		INSERT INTO deposit_balance_readings (
			deposit_wallet_id, chain_asset_id, blockchain_id, from_position, to_position, balance, read_at,
			earlier_from_position, earlier_to_position, earlier_balance, compared_at
		) VALUES (?, ?, ?, 1, 1, 0, now() - interval '25 hours', 1, 1, 0, now() - interval '25 hours')`,
		wallet, native, network)

	collector := newMetricsCollector(openRuntimeDatabase(t, ownerDB), nil, nil)
	var clock atomic.Int64
	clock.Store(time.Now().UnixNano())
	collector.now = func() time.Time { return time.Unix(0, clock.Load()) }
	render := func() string {
		t.Helper()
		collector.mu.Lock()
		collector.expires = time.Time{}
		collector.mu.Unlock()
		rendered, err := collector.render(context.Background())
		if err != nil {
			t.Fatalf("render metrics as the runtime role: %v", err)
		}
		return rendered
	}
	series := fmt.Sprintf(`fiatless_deposit_balance_check_oldest_due_seconds{network="tron-%s",network_id="%s"}`,
		network.String()[:8], network)
	rendered := render()
	requireGauge(t, rendered, series, time.Hour.Seconds(), ageSlack)
	read, _ := gaugeValue(rendered, series)
	clock.Add(int64(20 * time.Second))
	requireGauge(t, render(), series, read+20, 0.001)

	mustSeed(t, ownerDB, `UPDATE deposit_balance_readings SET read_at = now(), compared_at = now()
		WHERE deposit_wallet_id = ?`, wallet)
	clock.Add(int64(unsweptRefresh))
	render()
	// The read runs beside the scrape and can finish before render returns; a finished one stamped the clock.
	collector.oldestDue.mu.Lock()
	running, at := collector.oldestDue.running, collector.oldestDue.at
	collector.oldestDue.mu.Unlock()
	if running != nil {
		<-running
	} else if !at.Equal(time.Unix(0, clock.Load())) {
		t.Fatal("premise: no next read was started")
	}
	requireGauge(t, render(), series, 0, 0)
	clock.Add(int64(20 * time.Second))
	requireGauge(t, render(), series, 0, 0)
}

// Open incidents count by kind, a closed one does not, and only a wallet whose last read failed counts as unread.
func TestMetricsExportOpenDepositGapsAndUnreadWallets(t *testing.T) {
	ownerDB := testutil.NewPostgresDB(t)
	network := seedHaltedCheckpoint(t, ownerDB)
	native := provisioning.DeriveCanonicalAssetID(network, "native")
	meta := uuid.New()
	testutil.SeedCustodyRoot(t, ownerDB, meta, network, "TTreasury")
	wallets := make([]uuid.UUID, 3)
	for i := range wallets {
		wallets[i] = uuid.New()
		address := fmt.Sprintf("TDeposit%d", i)
		mustSeed(t, ownerDB, `
			INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`, wallets[i], address, meta, i+1, fmt.Sprintf("m/44h/195h/0h/0/%d", i+1))
		mustSeed(t, ownerDB, `
			INSERT INTO deposit_wallets (
				id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by, history_sync_status, history_sync_completed_at
			) VALUES (?, ?, ?, ?, 'default', ?, 'active', 'metrics test', 'completed', now())`,
			wallets[i], network, wallets[i], fmt.Sprintf("customer-%d", i), address)
	}
	gap := func(wallet uuid.UUID, chain, counted string) uuid.UUID {
		var id uuid.UUID
		if err := ownerDB.Raw(`
			INSERT INTO deposit_gap_incidents (
				blockchain_id, deposit_wallet_id, chain_asset_id, kind, position, chain_balance, ledger_balance, delta
			) VALUES (?, ?, ?, CASE WHEN ?::numeric > ?::numeric THEN 'deposit_gap' ELSE 'ledger_above_chain' END,
			          1, ?::numeric, ?::numeric, ?::numeric - ?::numeric)
			RETURNING id`, network, wallet, native, chain, counted, chain, counted, chain, counted).
			Row().Scan(&id); err != nil {
			t.Fatalf("open an incident: %v", err)
		}
		return id
	}
	gap(wallets[0], "8", "5")
	gap(wallets[1], "2", "5")
	resolved := gap(wallets[2], "9", "5")
	mustSeed(t, ownerDB, `UPDATE deposit_gap_incidents SET status = 'resolved', closed_at = clock_timestamp() WHERE id = ?`,
		resolved)
	mustSeed(t, ownerDB, `
		INSERT INTO deposit_balance_read_failures (deposit_wallet_id, failed_at)
		VALUES (?, clock_timestamp()), (?, NULL)`, wallets[0], wallets[1])

	rendered, err := newMetricsCollector(openRuntimeDatabase(t, ownerDB), nil, nil).render(context.Background())
	if err != nil {
		t.Fatalf("render metrics as the runtime role: %v", err)
	}
	for _, want := range []string{
		`fiatless_deposit_gap_incidents_open{kind="deposit_gap"} 1` + "\n",
		`fiatless_deposit_gap_incidents_open{kind="ledger_above_chain"} 1` + "\n",
		`fiatless_deposit_balance_read_failures{network="tron-` + network.String()[:8] + `",network_id="` +
			network.String() + `"} 1` + "\n",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered output missing %q:\n%s", want, rendered)
		}
	}
}
