package server

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/google/uuid"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"
)

// Open incidents count by kind, a closed one does not, and only a wallet whose last read failed counts as unread.
func TestMetricsExportOpenDepositGapsAndUnreadWallets(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	defer cleanup()

	ownerDB := testutil.NewPostgresDB(t)
	network := seedHaltedCheckpoint(t, ownerDB)
	native := provisioning.DeriveCanonicalAssetID(network, "native")
	meta := uuid.New()
	mustSeed(t, ownerDB, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, 'TTreasury', ?)`,
		meta, network)
	wallets := make([]uuid.UUID, 3)
	for i := range wallets {
		wallets[i] = uuid.New()
		address := fmt.Sprintf("TDeposit%d", i)
		mustSeed(t, ownerDB, `
			INSERT INTO wallets (id, address, meta_id, "index", derivation_path, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, now(), now())`, wallets[i], address, meta, i+1, fmt.Sprintf("m/44h/195h/0h/0/%d", i+1))
		mustSeed(t, ownerDB, `
			INSERT INTO deposit_wallets (
				id, blockchain_id, wallet_id, external_id, requested_address_type, actual_address_type, address, status,
				next_attempt_at, completed_at, requested_by, history_sync_status, history_sync_completed_at
			) VALUES (?, ?, ?, ?, 'default', 'default', ?, 'active', NULL, now(), 'metrics test', 'completed', now())`,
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
		`fiatless_deposit_balance_read_failures{network_id="` + network.String() + `"} 1` + "\n",
	} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("rendered output missing %q:\n%s", want, rendered)
		}
	}
}
