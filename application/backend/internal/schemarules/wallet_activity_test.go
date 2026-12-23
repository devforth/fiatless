package schemarules

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"

	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// A customer wallet on the fixture's network, without movements.
func (f *balanceFixture) customer(t *testing.T, index int, address string) uuid.UUID {
	t.Helper()
	wallet := uuid.New()
	mustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT ?, ?, meta_id, ?, ? FROM wallets WHERE id = ?`,
		wallet, address, index, fmt.Sprintf("m/44h/0h/0h/0/%d", index), f.walletID)
	return wallet
}

// The wallet's kept last activity, "no row" when it has none, and the balance view's latest across its assets.
func (f *balanceFixture) activity(t *testing.T, wallet uuid.UUID) (kept, view string) {
	t.Helper()
	if err := f.db.Raw(`
		SELECT COALESCE((SELECT COALESCE(last_activity_at::text, 'none') FROM wallet_activity WHERE wallet_id = ?),
		                'no row'),
		       COALESCE((SELECT max(last_activity_at)::text FROM wallet_asset_balances WHERE wallet_id = ?), 'none')`,
		wallet, wallet).Row().Scan(&kept, &view); err != nil {
		t.Fatal(err)
	}
	return kept, view
}

func (f *balanceFixture) requireActivity(t *testing.T, step string, wallet uuid.UUID, want string) {
	t.Helper()
	kept, view := f.activity(t, wallet)
	if kept != want {
		t.Fatalf("%s: the kept last activity is %s, want %s", step, kept, want)
	}
	// No row and a NULL date both read as no activity; the view's latest is the list's date.
	if (view == "none") != (want == "none" || want == "no row") || (view != "none" && view != want) {
		t.Fatalf("%s: the balance view's latest activity is %s, the kept one %s", step, view, want)
	}
}

// Each wallet keeps the time of its newest movement whose transaction is not reverted, as the balance view beside the
// Wallets list answers it, through every write that changes it: a later movement, a revert and an inclusion again, a
// time-less event, an event whose time moves, and an effect that goes.
func TestAWalletKeepsTheTimeOfItsNewestCountedMovement(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TWalletActivityTreasury00000000001")
	const address = "TWalletActivityCustomer00000000001"
	wallet := f.customer(t, 1, address)
	f.requireActivity(t, "a wallet that never moved", wallet, "no row")

	first := f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "1")
	f.requireActivity(t, "its first movement", wallet, first.blockTime)
	second := f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "2")
	f.requireActivity(t, "a later movement", wallet, second.blockTime)

	revert := `UPDATE chain_transactions SET state = 'reverted', reverted_at = now() WHERE id = ?`
	mustExec(t, f.db, revert, second.transactionID)
	f.requireActivity(t, "its newest transaction reverted", wallet, first.blockTime)
	mustExec(t, f.db, `UPDATE chain_transactions SET state = 'detected', reverted_at = NULL WHERE id = ?`,
		second.transactionID)
	f.requireActivity(t, "the transaction included again", wallet, second.blockTime)

	timeless := f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "3")
	mustExec(t, f.db, `UPDATE chain_events SET event_time = NULL WHERE id = ?`, timeless.eventID)
	f.requireActivity(t, "a newer movement without a time", wallet, second.blockTime)

	var moved string
	if err := f.db.Raw(`
		UPDATE chain_events SET event_time = event_time + interval '1 day' WHERE id = ? RETURNING event_time::text`,
		first.eventID).Row().Scan(&moved); err != nil {
		t.Fatal(err)
	}
	f.requireActivity(t, "an older event's time moved past the newest", wallet, moved)
	mustExec(t, f.db, `DELETE FROM chain_effects WHERE event_id = ?`, first.eventID)
	f.requireActivity(t, "that effect gone", wallet, second.blockTime)
	mustExec(t, f.db, revert, second.transactionID)
	f.requireActivity(t, "every dated transaction reverted", wallet, "none")

	// The triggers write as the role that writes effects.
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		mustExec(t, runtime, `
			INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
			    amount, raw_amount, kind)
			VALUES (gen_random_uuid(), ?, ?, 'activity:runtime', 1, ?, ?, 4, '4', 'balance_delta')`,
			f.blockchainID, first.eventID, f.assetID, address)
	})
	f.requireActivity(t, "an effect the runtime wrote", wallet, moved)
}

// wallet_activity is written by its triggers alone: a direct write and a direct recount are refused, and a wallet's
// row goes with the wallet.
func TestTheLastActivityIsWrittenOnlyByItsTriggers(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TWalletActivityTreasury00000000002")
	const address = "TWalletActivityCustomer00000000002"
	wallet := f.customer(t, 1, address)
	moved := f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "1")
	f.requireActivity(t, "its movement", wallet, moved.blockTime)

	for name, write := range map[string]string{
		"an update":         `UPDATE wallet_activity SET last_activity_at = now() WHERE wallet_id = ?`,
		"a delete":          `DELETE FROM wallet_activity WHERE wallet_id = ?`,
		"a direct recount":  `SELECT public.recount_wallet_activity(ARRAY[?::uuid])`,
		"an insert of none": `INSERT INTO wallet_activity (wallet_id, blockchain_id) SELECT ?, blockchain_id FROM wallet_meta LIMIT 1`,
	} {
		var refused *pgconn.PgError
		if err := f.db.Transaction(func(tx *gorm.DB) error { return tx.Exec(write, wallet).Error }); !errors.As(err, &refused) ||
			refused.Code != "55000" {
			t.Fatalf("%s of wallet_activity = %v, want the 55000 refusal", name, err)
		}
	}
	f.requireActivity(t, "after the refused writes", wallet, moved.blockTime)

	// The custody checks after the test read the movements too: only the wallet goes, with what it moved.
	mustExec(t, f.db, `DELETE FROM chain_effects WHERE event_id = ?`, moved.eventID)
	mustExec(t, f.db, `DELETE FROM wallets WHERE id = ?`, wallet)
	var left int64
	if err := f.db.Raw(`SELECT count(*) FROM wallet_activity WHERE wallet_id = ?`, wallet).Row().Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("a deleted wallet left %d kept rows", left)
	}
}

// A network's start-over leaves none of its kept rows, the treasury's included, whose wallet it keeps.
func TestAStartOverLeavesNoLastActivityOfItsNetwork(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TWalletActivityTreasury00000000003")
	const address = "TWalletActivityCustomer00000000003"
	f.customer(t, 1, address)
	f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "1")
	f.effect(t, "detected", "observed", "provisional", "balance_delta", f.walletAddress, "-1")
	f.requireActivity(t, "the treasury's movement", f.walletID, f.lastBlockTime(t))
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		if err := runtime.Exec(`SELECT public.purge_network_data(?, true)`, f.blockchainID).Error; err != nil {
			t.Fatalf("start the network over: %v", err)
		}
	})
	var left int64
	if err := f.db.Raw(`SELECT count(*) FROM wallet_activity`).Row().Scan(&left); err != nil {
		t.Fatal(err)
	}
	if left != 0 {
		t.Fatalf("the start-over left %d kept rows", left)
	}
	f.requireActivity(t, "the treasury after the start-over", f.walletID, "no row")
}

func (f *balanceFixture) lastBlockTime(t *testing.T) string {
	t.Helper()
	var at string
	if err := f.db.Raw(`SELECT max(event_time)::text FROM chain_events WHERE blockchain_id = ?`, f.blockchainID).
		Row().Scan(&at); err != nil {
		t.Fatal(err)
	}
	return at
}

// Migration 212 fills wallet_activity from the movements a database already holds, as the triggers keep it after.
func TestTheLastActivityMigrationFillsWhatTheTriggersKeep(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TWalletActivityTreasury00000000004")
	for index, address := range []string{"TWalletActivityCustomer00000000041", "TWalletActivityCustomer00000000042",
		"TWalletActivityCustomer00000000043"} {
		f.customer(t, index+1, address)
		for range index + 1 {
			f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "1")
		}
	}
	reverted := f.effect(t, "detected", "observed", "provisional", "balance_delta", "TWalletActivityCustomer00000000043", "1")
	mustExec(t, f.db, `UPDATE chain_transactions SET state = 'reverted', reverted_at = now() WHERE id = ?`,
		reverted.transactionID)
	f.customer(t, 9, "TWalletActivityCustomer00000000049")

	source, err := os.ReadFile(filepath.Join(testutil.MigrationsDir(t), "212_a_wallet_keeps_its_last_activity.up.sql"))
	if err != nil {
		t.Fatal(err)
	}
	backfill := regexp.MustCompile(`(?s)INSERT INTO public\.wallet_activity .*?;`).Find(source)
	if backfill == nil {
		t.Fatal("migration 212 holds no INSERT INTO public.wallet_activity")
	}
	const rows = `SELECT string_agg(wallet_id::text || ' ' || blockchain_id::text || ' ' ||
		COALESCE(last_activity_at::text, 'none'), ', ' ORDER BY wallet_id) FROM wallet_activity`
	var kept, filled string
	if err := f.db.Raw(rows).Row().Scan(&kept); err != nil {
		t.Fatal(err)
	}
	testutil.WithTriggersDisabled(t, f.db, "wallet_activity", func(tx *gorm.DB) {
		mustExec(t, tx, `DELETE FROM wallet_activity`)
		mustExec(t, tx, string(backfill))
		if err := tx.Raw(rows).Row().Scan(&filled); err != nil {
			t.Fatal(err)
		}
	})
	if filled != kept {
		t.Fatalf("the migration fills\n%s\nwhere the triggers keep\n%s", filled, kept)
	}
}

// A recount reads a wallet's newest movements by its time index, never all of them: a treasury moves in every block. On
// statistics from before its movements, on none and on fresh ones, recounting a treasury of 2,000 movements reads a few.
func TestTheLastActivityRecountReadsOnlyAHotWalletsNewestMovements(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TWalletActivityHotTreasury00000001")
	mustExec(t, f.db, `ANALYZE`)
	mustExec(t, f.db, `
		INSERT INTO chain_transactions (id, blockchain_id, tx_hash, state, effective_policy_id, effective_policy_version,
		    required_confirmation_count, current_confirmation_count, remaining_confirmation_count, progress_percent,
		    confirmation_calculated_at, scanner_stale)
		SELECT gen_random_uuid(), ?, 'hot:' || n, 'detected', ?, ?, ?, 0, ?, 0, now(), false
		  FROM generate_series(1, 2000) AS n`,
		f.blockchainID, f.policyID, f.policyVersion, requiredConfirmations, requiredConfirmations)
	mustExec(t, f.db, `
		INSERT INTO chain_events (id, blockchain_id, chain_transaction_id, event_key, tx_id, event_kind, source, status,
		    finality, allowlist_revision, event_time)
		SELECT gen_random_uuid(), blockchain_id, id, tx_hash, tx_hash, 'transfer', 'indexer', 'observed', 'provisional',
		       ?, timestamptz '`+balanceViewBlockTime+`' + make_interval(secs => split_part(tx_hash, ':', 2)::int)
		  FROM chain_transactions WHERE blockchain_id = ? AND tx_hash LIKE 'hot:%'`, f.revision, f.blockchainID)
	mustExec(t, f.db, `
		INSERT INTO chain_effects (id, blockchain_id, event_id, effect_key, effect_index, chain_asset_id, address,
		    amount, raw_amount, kind)
		SELECT gen_random_uuid(), blockchain_id, id, event_key, 0, ?, ?, -1, '-1', 'balance_delta'
		  FROM chain_events WHERE blockchain_id = ? AND event_key LIKE 'hot:%'`,
		f.assetID, f.walletAddress, f.blockchainID)
	f.requireActivity(t, "2,000 movements", f.walletID, f.lastBlockTime(t))
	for _, state := range []struct{ label, sql string }{
		{"statistics from before the movements", ""}, {"no statistics", clearStatistics},
		{"fresh statistics", "VACUUM ANALYZE"},
	} {
		if state.sql != "" {
			mustExec(t, f.db, state.sql)
		}
		testutil.WithTriggersDisabled(t, f.db, "wallet_activity", func(tx *gorm.DB) {
			mustExec(t, tx, `DISCARD PLANS`)
			before := testutil.RowsRead(t, tx, "wallet_movements")
			mustExec(t, tx, `SELECT public.recount_wallet_activity(ARRAY[?::uuid])`, f.walletID)
			if read := testutil.RowsRead(t, tx, "wallet_movements") - before; read > 10 {
				t.Errorf("%s: recounting the treasury read %d of its movements, want its newest few", state.label, read)
			}
		})
	}
}

// The SQL block of the Lanes alert page that holds marker.
func lanesRunbookBlock(t *testing.T, marker string) string {
	t.Helper()
	page, err := os.ReadFile("../../../frontend/docs-site/operate/alerts/lanes.md")
	if err != nil {
		t.Fatal(err)
	}
	for _, block := range regexp.MustCompile("(?s)```sql\n(.*?)```").FindAllSubmatch(page, -1) {
		if strings.Contains(string(block[1]), marker) {
			return string(block[1])
		}
	}
	t.Fatalf("the Lanes alert page has no SQL block holding %q", marker)
	return ""
}

// The runbook's check lists each wallet whose kept date parts from its movements, and its rebuild repairs them: a
// moved date, a date kept for a wallet with no movement, and a row naming another network.
func TestTheRunbookFindsAndRebuildsADriftedLastActivity(t *testing.T) {
	f := seedBalanceFixture(t, "tron", "2b6653dc", "TWalletActivityTreasury00000000005")
	moved, idle, elsewhere := f.customer(t, 1, "TWalletActivityCustomer00000000051"),
		f.customer(t, 2, "TWalletActivityCustomer00000000052"), f.customer(t, 3, "TWalletActivityCustomer00000000053")
	// Two movements apiece, so a rebuild that dated by the oldest would differ.
	for _, address := range []string{"TWalletActivityCustomer00000000051", "TWalletActivityCustomer00000000053"} {
		f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "1")
		f.effect(t, "detected", "observed", "provisional", "balance_delta", address, "2")
	}
	check := lanesRunbookBlock(t, "-- Wallets whose kept last activity")
	listed := func() string {
		var drifted *string
		if err := f.db.Raw(`SELECT string_agg(wallet_id::text, ' ' ORDER BY wallet_id) FROM (` +
			strings.TrimSuffix(strings.TrimSpace(check), ";") + `) AS drifted`).Row().Scan(&drifted); err != nil {
			t.Fatalf("the runbook's check: %v", err)
		}
		if drifted == nil {
			return ""
		}
		return *drifted
	}
	if drifted := listed(); drifted != "" {
		t.Fatalf("before any drift the check lists %s", drifted)
	}
	other := seedBalanceNetwork(t, f.db, "tron", "0xcd8690dc", "TWalletActivityOtherTreasury000005")
	testutil.WithTriggersDisabled(t, f.db, "wallet_activity", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE wallet_activity SET last_activity_at = last_activity_at + interval '1 day' WHERE wallet_id = ?`,
			moved)
		mustExec(t, tx, `INSERT INTO wallet_activity (wallet_id, blockchain_id, last_activity_at) VALUES (?, ?, now())`,
			idle, f.blockchainID)
		mustExec(t, tx, `UPDATE wallet_activity SET blockchain_id = ? WHERE wallet_id = ?`, other.blockchainID, elsewhere)
	})
	want := []string{moved.String(), idle.String(), elsewhere.String()}
	sort.Strings(want)
	if drifted := listed(); drifted != strings.Join(want, " ") {
		t.Fatalf("the check lists %q, want the three drifted wallets %q", drifted, strings.Join(want, " "))
	}
	mustExec(t, f.db, lanesRunbookBlock(t, "DELETE FROM public.wallet_activity;"))
	if drifted := listed(); drifted != "" {
		t.Fatalf("after the rebuild the check lists %s", drifted)
	}
}
