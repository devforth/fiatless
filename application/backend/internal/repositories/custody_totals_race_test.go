package repositories

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/testutil"
)

// Two writers at once on one address and one treasury, the first holding its write while the second waits for its
// row: neither is lost when both commit, and the rolled-back one leaves nothing (migration 138's totals).
func TestTwoWritersAtOnceKeepEachCustodyTotal(t *testing.T) {
	t.Parallel()
	for _, outcome := range []string{"commits", "rolls back"} {
		t.Run("the first "+outcome, func(t *testing.T) {
			db := testutil.NewPostgresDB(t)
			network, treasury, account := uuid.New(), "TCustodyRaceTreasury000000000001", uuid.New()
			native := provisioning.DeriveCanonicalAssetID(network, "native")
			coin, chain := uuid.New(), uuid.New()
			testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol, is_active) VALUES (?, ?, 'Race', 'RAC', true)`,
				coin, "rac-"+network.String()[:8])
			testutil.MustExec(t, db, `
				INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active) VALUES (?, ?, 'Race', 'RAC', ?, true)`,
				chain, "tron-"+network.String()[:8], coin)
			testutil.MustExec(t, db, `
				INSERT INTO blockchains (id, chain_id, name, symbol, network) VALUES (?, ?, 'Race', 'RAC', 'testnet')`,
				network, chain)
			if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
				BlockchainID: network, Namespace: "tron", Reference: "0xcd8690dc", NativeDecimals: 6,
				RequiredConfirmations: 2, ProvisioningReason: "custody totals race", VerificationSource: "test",
			}}, "custody-totals-race"); err != nil {
				t.Fatal(err)
			}
			var policy uuid.UUID
			var version int64
			if err := db.Raw(`SELECT policy_id, policy_version FROM confirmation_policy_heads WHERE blockchain_id = ?`,
				network).Row().Scan(&policy, &version); err != nil {
				t.Fatal(err)
			}
			testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
				uuid.New(), treasury, network)
			testutil.MustExec(t, db, `INSERT INTO project_asset_accounts (id, blockchain_id, chain_asset_id) VALUES (?, ?, ?)`,
				account, network, native)
			// Two of the treasury's movements, still observed.
			events := make([]uuid.UUID, 2)
			for index, amount := range []string{"5", "7"} {
				tx, event := uuid.New(), uuid.New()
				hash := fmt.Sprintf("%064x", 0xace0+index)
				testutil.MustExec(t, db, `
					INSERT INTO chain_transactions (
						id, blockchain_id, tx_hash, inclusion_position, state, effective_policy_id, effective_policy_version,
						confirmation_mode, required_confirmation_count, current_confirmation_count,
						remaining_confirmation_count, progress_percent, required_position, confirmation_calculated_at,
						scanner_stale)
					VALUES (?, ?, ?, 3, 'confirming', ?, ?, 'count', 2, 1, 1, 50, 4, now(), false)`,
					tx, network, hash, policy, version)
				testutil.MustExec(t, db, `
					INSERT INTO chain_events (
						id, blockchain_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
						source, status, finality, allowlist_revision, event_time)
					VALUES (?, ?, 3, ?, ?, ?, ?, 'transfer', 'indexer', 'observed', 'provisional', 1, now())`,
					event, network, hash, tx, "race:"+hash, hash)
				testutil.MustExec(t, db, `
					INSERT INTO chain_effects (
						id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount, kind)
					VALUES (?, ?, ?, 'race:0', 0, ?, ?, ?::numeric, ?, 'balance_delta')`,
					uuid.New(), network, event, native, treasury, amount, amount)
				events[index] = event
			}
			audit := func() uuid.UUID {
				id := uuid.New()
				testutil.MustExec(t, db, `
					INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, occurred_at)
					VALUES (?, 'system', 'custody-totals-race', 'ledger.adjustment', 'project_asset_account', ?,
					        clock_timestamp())`, id, account.String())
				return id
			}
			// One statement per writer: its movement confirms, and an adjustment posts to the treasury.
			write := func(tx *gorm.DB, event uuid.UUID, amount string, audit uuid.UUID) error {
				if err := tx.Exec(`UPDATE chain_events SET status = 'canonical', finality = 'confirmed' WHERE id = ?`,
					event).Error; err != nil {
					return err
				}
				return tx.Exec(`
					INSERT INTO project_asset_postings (
						id, project_asset_account_id, blockchain_id, chain_asset_id, direction, amount, raw_amount, role,
						source_type, audit_event_id, created_by, effective_at)
					VALUES (gen_random_uuid(), ?, ?, ?, 'credit', ?::numeric, ?, 'adjustment', 'operator_adjustment', ?,
					        'custody-totals-race', now())`, account, network, native, amount, amount, audit).Error
			}

			runtimeDSN := testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)
			holder, err := gorm.Open(postgres.Open(runtimeDSN), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			waiter, err := gorm.Open(postgres.Open(runtimeDSN), &gorm.Config{})
			if err != nil {
				t.Fatal(err)
			}
			defer func() {
				for _, pool := range []*gorm.DB{holder, waiter} {
					if plain, err := pool.DB(); err == nil {
						_ = plain.Close()
					}
				}
			}()
			first, second := audit(), audit()
			hold := holder.Begin()
			if err := write(hold, events[0], "5", first); err != nil {
				t.Fatal(err)
			}
			var holderPID int
			if err := hold.Raw(`SELECT pg_backend_pid()`).Row().Scan(&holderPID); err != nil {
				t.Fatal(err)
			}
			waited := make(chan error, 1)
			go func() {
				waited <- waiter.Transaction(func(tx *gorm.DB) error { return write(tx, events[1], "2", second) })
			}()
			deadline := time.Now().Add(20 * time.Second)
			for {
				var blocked bool
				// As the runtime: another role's waits read as NULL in pg_stat_activity.
				if err := holder.Raw(`
					SELECT EXISTS (SELECT 1 FROM pg_stat_activity
					                WHERE ? = ANY (pg_blocking_pids(pid)) AND wait_event_type = 'Lock')`,
					holderPID).Row().Scan(&blocked); err != nil {
					t.Fatal(err)
				}
				if blocked {
					break
				}
				select {
				case err := <-waited:
					t.Fatalf("the second writer finished before the first ended: %v", err)
				default:
				}
				if time.Now().After(deadline) {
					t.Fatal("the second writer never waited for the first's total")
				}
				time.Sleep(20 * time.Millisecond)
			}
			want := "12 7"
			if outcome == "commits" {
				err = hold.Commit().Error
			} else {
				err, want = hold.Rollback().Error, "7 2"
			}
			if err != nil {
				t.Fatal(err)
			}
			select {
			case err := <-waited:
				if err != nil {
					t.Fatalf("the second writer: %v", err)
				}
			case <-time.After(20 * time.Second):
				t.Fatal("the second writer never finished")
			}
			var totals string
			if err := db.Raw(`
				SELECT trim_scale((SELECT confirmed FROM chain_address_balances
				                    WHERE blockchain_id = ? AND chain_asset_id = ? AND address = ?))::text || ' ' ||
				       trim_scale((SELECT posted FROM treasury_posted_balances
				                    WHERE blockchain_id = ? AND chain_asset_id = ?))::text`,
				network, native, treasury, network, native).Row().Scan(&totals); err != nil {
				t.Fatal(err)
			}
			if totals != want {
				t.Fatalf("the treasury keeps %s (custody, count), want %s", totals, want)
			}
		})
	}
}
