package quarantine

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
	"gorm.io/gorm"
)

func TestMain(m *testing.M) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		fmt.Fprintln(os.Stderr, "failed to start shared postgres:", err)
		os.Exit(1)
	}
	code := m.Run()
	cleanup()
	os.Exit(code)
}

type network struct {
	db           *gorm.DB
	blockchainID uuid.UUID
	assetID      uuid.UUID
}

func seedNetwork(t *testing.T) network {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	testutil.MustExec(t, db, `INSERT INTO coins (id, code, name, symbol)
		VALUES (?, ?, 'Tronix', 'TRX')`, coinID, "trx-"+suffix)
	testutil.MustExec(t, db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	testutil.MustExec(t, db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'quarantine test', 'TRX', ?)`, blockchainID, chainID, string(models.TronTestnetNile))
	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x2b6653dc",
		NativeDecimals: 6, RequiredConfirmations: 1,
		ProvisioningReason: "quarantine test", VerificationSource: "test",
	}}, "quarantine-test"); err != nil {
		t.Fatalf("provision the network: %v", err)
	}
	var assetID uuid.UUID
	if err := db.Raw(`SELECT id FROM chain_assets WHERE blockchain_id = ? AND standard = 'native'`,
		blockchainID).Row().Scan(&assetID); err != nil {
		t.Fatalf("read the native asset: %v", err)
	}
	return network{db: db, blockchainID: blockchainID, assetID: assetID}
}

func (n network) state(t *testing.T, lane string, item uuid.UUID) string {
	t.Helper()
	var state string
	if err := n.db.Raw(`
		SELECT COALESCE(max(CASE WHEN quarantined_at IS NULL THEN 'counting' ELSE 'operator_attention' END || '/' ||
		                    consecutive_failures || '/' || failure_code), 'none')
		  FROM lane_item_quarantine WHERE lane = ? AND item_id = ?`, lane, item).Scan(&state).Error; err != nil {
		t.Fatal(err)
	}
	return state
}

// How many of these (item, asset) pairs a claim carrying Filter would still see.
func claimable(t *testing.T, db *gorm.DB, asset bool, lanes []string, pairs ...[2]uuid.UUID) int {
	t.Helper()
	values := make([]string, 0, len(pairs))
	args := make([]any, 0, 2*len(pairs))
	for _, pair := range pairs {
		values = append(values, "(?::uuid, ?::uuid)")
		args = append(args, pair[0], pair[1])
	}
	assetColumn := ""
	if asset {
		assetColumn = "candidate.asset"
	}
	var seen int
	if err := db.Raw(`SELECT count(*) FROM (VALUES `+strings.Join(values, ", ")+`) AS candidate(id, asset)
		WHERE `+Filter("candidate.id", assetColumn, lanes...), args...).Scan(&seen).Error; err != nil {
		t.Fatalf("claim through the filter: %v", err)
	}
	return seen
}

func TestAnItemFailingTheSameWayNTimesInARowWaitsForAnOperator(t *testing.T) {
	n := seedNetwork(t)
	payout, other := uuid.New(), uuid.New()
	item := Item{Lane: Payout, ID: payout, BlockchainID: n.blockchainID}
	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		for failure := 1; failure < Threshold; failure++ {
			if err := Fail(db, item, "withdrawal_not_loadable"); err != nil {
				t.Fatalf("failure %d: %v", failure, err)
			}
		}
		if got := n.state(t, Payout, payout); got != fmt.Sprintf("counting/%d/withdrawal_not_loadable", Threshold-1) {
			t.Fatalf("after %d failures the payout is %s, want still counting", Threshold-1, got)
		}
		if got := claimable(t, db, false, []string{Payout}, [2]uuid.UUID{payout}, [2]uuid.UUID{other}); got != 2 {
			t.Fatalf("a claim sees %d of 2 payouts while one is only counting", got)
		}
		if err := Fail(db, item, "withdrawal_not_loadable"); err != nil {
			t.Fatal(err)
		}
		if got := claimable(t, db, false, []string{Payout}, [2]uuid.UUID{payout}, [2]uuid.UUID{other}); got != 1 {
			t.Fatalf("a claim sees %d payouts after the poison's last failure, want the other one only", got)
		}
		// A claim of another lane is not stopped by a payout's case.
		if got := claimable(t, db, false, []string{History}, [2]uuid.UUID{payout}); got != 1 {
			t.Fatal("a history claim skipped an item only the payout lane set aside")
		}
		// The waiting case keeps its evidence: neither a later failure nor a success rewrites it.
		if err := Fail(db, item, "settlement_refused"); err != nil {
			t.Fatal(err)
		}
		if err := Clear(db, Payout, nil, payout); err != nil {
			t.Fatal(err)
		}
	})
	want := fmt.Sprintf("operator_attention/%d/withdrawal_not_loadable", Threshold)
	if got := n.state(t, Payout, payout); got != want {
		t.Fatalf("the poison payout is %s, want %s", got, want)
	}
	var caseID uuid.UUID
	var stamped bool
	if err := n.db.Raw(`
		SELECT id, quarantined_at >= first_failed_at FROM lane_item_quarantine WHERE item_id = ?`,
		payout).Row().Scan(&caseID, &stamped); err != nil || !stamped {
		t.Fatalf("the case is not stamped when it was set aside: %v", err)
	}

	testutil.WithPostgresRole(t, n.db, testutil.PostgresAdminRole, func(db *gorm.DB) {
		testutil.RequireRefusal(t, db.Exec(`UPDATE lane_item_quarantine SET consecutive_failures = 1`).Error,
			"42501", "permission denied", "the console rewrites a count")
		testutil.RequireRefusal(t, db.Exec(`INSERT INTO lane_item_quarantine (lane, item_id, blockchain_id,
			failure_code, consecutive_failures, first_failed_at)
			VALUES ('payout', gen_random_uuid(), ?, 'x', 1, now())`, n.blockchainID).Error,
			"42501", "permission denied", "the console opens a case")
		// The console's own reads, as its role: the list shows the waiting case, and the door finds it.
		var listed []struct {
			ID     uuid.UUID `gorm:"column:id"`
			ItemID uuid.UUID `gorm:"column:item_id"`
		}
		if err := db.Raw(testutil.ConsoleSetAsideSQL(t, "SET_ASIDE_SQL")).Scan(&listed).Error; err != nil ||
			len(listed) != 1 || listed[0].ID != caseID || listed[0].ItemID != payout {
			t.Fatalf("the console lists %+v (%v), want the waiting payout alone", listed, err)
		}
		var found int64
		if err := db.Raw(`SELECT count(*) FROM (`+testutil.ConsoleSetAsideSQL(t, "CASE_SQL")+`) AS waiting`,
			caseID).Scan(&found).Error; err != nil || found != 1 {
			t.Fatalf("the door finds %d cases (%v), want the payout's", found, err)
		}
		returned := db.Exec(testutil.ConsoleSetAsideSQL(t, "RETURN_SQL"), caseID)
		if returned.Error != nil || returned.RowsAffected != 1 {
			t.Fatalf("the console returns the payout: %d rows, %v", returned.RowsAffected, returned.Error)
		}
	})
	if got := n.state(t, Payout, payout); got != "none" {
		t.Fatalf("after the door the payout is %s, want back in its lane with no count", got)
	}
	if got := claimable(t, n.db, false, []string{Payout}, [2]uuid.UUID{payout}); got != 1 {
		t.Fatal("a claim still skips the returned payout")
	}
}

func TestAnotherFailureOrASuccessStartsANewRun(t *testing.T) {
	n := seedNetwork(t)
	job := uuid.New()
	item := Item{Lane: History, ID: job, BlockchainID: n.blockchainID}
	fail := func(db *gorm.DB, code string, times int) {
		t.Helper()
		for range times {
			if err := Fail(db, item, code); err != nil {
				t.Fatal(err)
			}
		}
	}
	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		fail(db, "history_claim_refused", Threshold-1)
		fail(db, "history_completion_refused", 1)
		if got := n.state(t, History, job); got != "counting/1/history_completion_refused" {
			t.Fatalf("a different failure left %s, want a new run of 1", got)
		}
		fail(db, "history_completion_refused", Threshold-2)
		if err := Clear(db, History, nil, job); err != nil {
			t.Fatal(err)
		}
		if got := n.state(t, History, job); got != "none" {
			t.Fatalf("a success left %s, want the run ended", got)
		}
		fail(db, "history_completion_refused", Threshold-1)
	})
	if got := n.state(t, History, job); got != fmt.Sprintf("counting/%d/history_completion_refused", Threshold-1) {
		t.Fatalf("the job is %s, want counting after a success broke the run", got)
	}
}

// A door that ends an item ends its case, waiting or counting, and no other lane's or item's.
func TestADoorThatEndsAnItemEndsItsCase(t *testing.T) {
	n := seedNetwork(t)
	waiting, counting, other := uuid.New(), uuid.New(), uuid.New()
	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		fail := func(lane string, item uuid.UUID, times int) {
			for range times {
				if err := Fail(db, Item{Lane: lane, ID: item, BlockchainID: n.blockchainID}, "settlement_refused"); err != nil {
					t.Fatal(err)
				}
			}
		}
		fail(Payout, waiting, Threshold)
		fail(Payout, counting, 1)
		fail(Payout, other, Threshold)
		fail(Reconciliation, waiting, Threshold)
		if err := End(db, Payout, waiting, counting); err != nil {
			t.Fatal(err)
		}
	})
	for _, item := range []struct {
		lane string
		id   uuid.UUID
		want string
	}{
		{Payout, waiting, "none"},
		{Payout, counting, "none"},
		{Payout, other, fmt.Sprintf("operator_attention/%d/settlement_refused", Threshold)},
		{Reconciliation, waiting, fmt.Sprintf("operator_attention/%d/settlement_refused", Threshold)},
	} {
		if got := n.state(t, item.lane, item.id); got != item.want {
			t.Errorf("%s %s is %s, want %s", item.lane, item.id, got, item.want)
		}
	}
}

func TestADepositWalletIsSetAsidePerAsset(t *testing.T) {
	n := seedNetwork(t)
	wallet, otherAsset := uuid.New(), uuid.New()
	sweeps := []string{SweepPlanning, SweepItem}
	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		for range Threshold {
			if err := Fail(db, Item{Lane: SweepItem, ID: wallet, BlockchainID: n.blockchainID,
				ChainAssetID: &n.assetID}, "reservation_failed"); err != nil {
				t.Fatal(err)
			}
		}
		if got := claimable(t, db, true, sweeps,
			[2]uuid.UUID{wallet, n.assetID}, [2]uuid.UUID{wallet, otherAsset}); got != 1 {
			t.Fatalf("planning sees %d of the wallet's two assets, want only the one not set aside", got)
		}
		// Clearing another asset's run leaves this case alone.
		if err := Clear(db, SweepItem, &otherAsset, wallet); err != nil {
			t.Fatal(err)
		}
		testutil.RequireRefusal(t, db.Exec(`INSERT INTO lane_item_quarantine (lane, item_id, blockchain_id,
			failure_code, consecutive_failures, first_failed_at)
			VALUES ('sweep_item', ?, ?, 'x', 1, now())`, wallet, n.blockchainID).Error,
			"23514", "ck_lane_item_quarantine_asset", "a sweep wallet without its asset")
		testutil.RequireRefusal(t, db.Exec(`INSERT INTO lane_item_quarantine (lane, item_id, chain_asset_id,
			blockchain_id, failure_code, consecutive_failures, first_failed_at)
			VALUES ('payout', ?, ?, ?, 'x', 1, now())`, wallet, n.assetID, n.blockchainID).Error,
			"23514", "ck_lane_item_quarantine_asset", "a payout carrying an asset")
		testutil.RequireRefusal(t, db.Exec(`INSERT INTO lane_item_quarantine (lane, item_id, blockchain_id,
			failure_code, consecutive_failures, first_failed_at, quarantined_at)
			VALUES ('payout', ?, ?, 'x', 5, now(), now() - interval '1 second')`, wallet, n.blockchainID).Error,
			"23514", "ck_lane_item_quarantine_times", "a case set aside before its first failure")
	})
	if got := n.state(t, SweepItem, wallet); got != fmt.Sprintf("operator_attention/%d/reservation_failed", Threshold) {
		t.Fatalf("the wallet is %s, want set aside for its asset", got)
	}
}

// A failure every retry repeats sets the item aside on its first time, over a run counting another failure; a case
// already waiting keeps its evidence.
func TestAnItemSetAsideAtOnceWaitsForAnOperatorFromItsFirstFailure(t *testing.T) {
	n := seedNetwork(t)
	counted, fresh := uuid.New(), uuid.New()
	sweeps := []string{SweepPlanning, SweepItem}
	testutil.WithPostgresRole(t, n.db, testutil.PostgresRuntimeRole, func(db *gorm.DB) {
		item := func(wallet uuid.UUID) Item {
			return Item{Lane: SweepItem, ID: wallet, BlockchainID: n.blockchainID, ChainAssetID: &n.assetID}
		}
		if err := Fail(db, item(counted), "reservation_failed"); err != nil {
			t.Fatal(err)
		}
		for _, wallet := range []uuid.UUID{counted, fresh} {
			if err := SetAside(db, item(wallet), "deposit_key_mismatch"); err != nil {
				t.Fatal(err)
			}
		}
		if got := claimable(t, db, true, sweeps,
			[2]uuid.UUID{counted, n.assetID}, [2]uuid.UUID{fresh, n.assetID}); got != 0 {
			t.Fatalf("planning sees %d of two wallets set aside", got)
		}
		if err := SetAside(db, item(fresh), "another_code"); err != nil {
			t.Fatal(err)
		}
	})
	for _, wallet := range []uuid.UUID{counted, fresh} {
		if got := n.state(t, SweepItem, wallet); got != "operator_attention/1/deposit_key_mismatch" {
			t.Fatalf("the wallet is %s, want set aside at once and keeping its first evidence", got)
		}
	}
}

func TestBackPressureIsNeverTheItemsFault(t *testing.T) {
	for _, tc := range []struct {
		err       error
		transient bool
	}{
		{&pgconn.PgError{Code: "08006"}, true},
		{&pgconn.PgError{Code: "40001"}, true},
		{&pgconn.PgError{Code: "40P01"}, true},
		{&pgconn.PgError{Code: "53300"}, true},
		{&pgconn.PgError{Code: "57014"}, true},
		{&pgconn.PgError{Code: "58030"}, true},
		{fmt.Errorf("lock: %w", &pgconn.PgError{Code: "55P03"}), true},
		{fmt.Errorf("claim: %w", context.DeadlineExceeded), true},
		{context.Canceled, true},
		{&net.OpError{Op: "dial", Err: errors.New("connection refused")}, true},
		{&pgconn.PgError{Code: "23514"}, false},
		{&pgconn.PgError{Code: "55000"}, false},
		{&pgconn.PgError{Code: "42501"}, false},
		{errors.New("EVM withdrawal destination is invalid"), false},
	} {
		if got := Transient(tc.err); got != tc.transient {
			t.Errorf("Transient(%v) = %t, want %t", tc.err, got, tc.transient)
		}
	}
}

func TestACodeNamesARefusalWithoutItsText(t *testing.T) {
	refusal := fmt.Errorf("settle: %w", &pgconn.PgError{
		Code: "23514", ConstraintName: "ck_withdrawals_lifecycle", Message: "TRVuP9e... is not the destination",
	})
	if got := Code("settlement_refused", refusal); got != "settlement_refused SQLSTATE 23514 ck_withdrawals_lifecycle" {
		t.Fatalf("Code = %q", got)
	}
	if got := Code("withdrawal_not_loadable", errors.New("destination 0xabc is invalid")); got != "withdrawal_not_loadable" {
		t.Fatalf("Code quoted error text: %q", got)
	}
	if got := Code(strings.Repeat("x", 200), nil); len(got) != maxCode {
		t.Fatalf("Code kept %d characters, want %d", len(got), maxCode)
	}
}
