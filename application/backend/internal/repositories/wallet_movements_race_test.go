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

// Two writers at once on one wallet's movement in one transaction, the first holding its write while the second waits
// for the kept row: each writes an effect or orphans an event of its own. Whether the first commits or rolls back, the
// kept movement is its history (migration 143): a recount that summed before its lock would keep the first's absence.
func TestTwoWritersAtOnceKeepEachWalletMovement(t *testing.T) {
	t.Parallel()
	writes := []string{"writes an effect", "orphans an event"}
	for _, first := range writes {
		for _, second := range writes {
			for _, outcome := range []string{"commits", "rolls back"} {
				testTwoWritersOnOneMovement(t, first, second, outcome)
			}
		}
	}
}

func testTwoWritersOnOneMovement(t *testing.T, first, second, outcome string) {
	t.Run("the first "+first+", the second "+second+", the first "+outcome, func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		network, address := uuid.New(), "TWalletMovementRace0000000000001"
		native := provisioning.DeriveCanonicalAssetID(network, "native")
		coin, chain, meta, wallet := uuid.New(), uuid.New(), uuid.New(), uuid.New()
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
			RequiredConfirmations: 2, ProvisioningReason: "wallet movements race", VerificationSource: "test",
		}}, "wallet-movements-race"); err != nil {
			t.Fatal(err)
		}
		var policy uuid.UUID
		var version int64
		if err := db.Raw(`SELECT policy_id, policy_version FROM confirmation_policy_heads WHERE blockchain_id = ?`,
			network).Row().Scan(&policy, &version); err != nil {
			t.Fatal(err)
		}
		testutil.MustExec(t, db, `INSERT INTO wallet_meta (id, main_wallet, blockchain_id) VALUES (?, ?, ?)`,
			meta, address, network)
		testutil.MustExec(t, db, `
			INSERT INTO wallets (id, address, meta_id, "index", derivation_path) VALUES (?, ?, ?, 0, 'm/0/0')`,
			wallet, address, meta)
		transaction, hash := uuid.New(), fmt.Sprintf("%064x", 0xbace)
		testutil.MustExec(t, db, `
			INSERT INTO chain_transactions (
				id, blockchain_id, tx_hash, inclusion_position, state, effective_policy_id, effective_policy_version,
				confirmation_mode, required_confirmation_count, current_confirmation_count,
				remaining_confirmation_count, progress_percent, required_position, confirmation_calculated_at,
				scanner_stale)
			VALUES (?, ?, ?, 3, 'confirming', ?, ?, 'count', 2, 1, 1, 50, 4, now(), false)`,
			transaction, network, hash, policy, version)
		event := func(db *gorm.DB, index int) uuid.UUID {
			id := uuid.New()
			testutil.MustExec(t, db, `
				INSERT INTO chain_events (
					id, blockchain_id, block_position, block_hash, chain_transaction_id, event_key, tx_id, event_kind,
					source, status, finality, allowlist_revision, event_time)
				VALUES (?, ?, 3, ?, ?, ?, ?, 'transfer', 'indexer', 'observed', 'provisional', 1,
				        timestamptz '2026-11-17 00:00:00+00' + make_interval(mins => ?))`,
				id, network, hash, transaction, fmt.Sprintf("race:%s:%d", hash, index), hash, index)
			return id
		}
		effect := func(db *gorm.DB, event uuid.UUID, amount string) error {
			return db.Exec(`
				INSERT INTO chain_effects (
					id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address, amount, raw_amount,
					kind)
				VALUES (gen_random_uuid(), ?, ?, 'race:0', 0, ?, ?, ?::numeric, ?, 'balance_delta')`,
				network, event, native, address, amount, amount).Error
		}
		held, waiting := event(db, 1), event(db, 2)
		if first == "orphans an event" {
			if err := effect(db, held, "5"); err != nil {
				t.Fatal(err)
			}
		}
		if second == "orphans an event" {
			if err := effect(db, waiting, "7"); err != nil {
				t.Fatal(err)
			}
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
		hold := holder.Begin()
		if first == "writes an effect" {
			err = effect(hold, held, "5")
		} else {
			err = hold.Exec(`UPDATE chain_events SET status = 'orphaned' WHERE id = ?`, held).Error
		}
		if err != nil {
			t.Fatal(err)
		}
		var holderPID int
		if err := hold.Raw(`SELECT pg_backend_pid()`).Row().Scan(&holderPID); err != nil {
			t.Fatal(err)
		}
		waited := make(chan error, 1)
		go func() {
			waited <- waiter.Transaction(func(tx *gorm.DB) error {
				if second == "orphans an event" {
					return tx.Exec(`UPDATE chain_events SET status = 'orphaned' WHERE id = ?`, waiting).Error
				}
				return effect(tx, waiting, "7")
			})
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
				t.Fatal("the second writer never waited for the first's movement")
			}
			time.Sleep(20 * time.Millisecond)
		}
		// The first's 5 counts unless it rolled back an effect or committed an orphaning; the second's 7 counts
		// unless it orphaned its event.
		want := 0
		if (first == "writes an effect") == (outcome == "commits") {
			want += 5
		}
		if second == "writes an effect" {
			want += 7
		}
		if outcome == "commits" {
			err = hold.Commit().Error
		} else {
			err = hold.Rollback().Error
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
		var kept string
		if err := db.Raw(`
			SELECT trim_scale(amount)::text || ' ' || to_char(event_time AT TIME ZONE 'UTC', 'HH24:MI')
			  FROM wallet_movements WHERE wallet_id = ? AND chain_asset_id = ? AND chain_transaction_id = ?`,
			wallet, native, transaction).Row().Scan(&kept); err != nil {
			t.Fatal(err)
		}
		// The latest of the two events' times, whichever wrote first: the second is 00:02.
		if kept != fmt.Sprintf("%d 00:02", want) {
			t.Fatalf("the wallet's movement keeps %s (amount, latest time), want %d 00:02", kept, want)
		}
	})
}
