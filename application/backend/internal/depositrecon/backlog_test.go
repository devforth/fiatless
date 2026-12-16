package depositrecon

import (
	"context"
	"fmt"
	"math"
	"slices"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// As a reader on a spent share reads: perRun assets in the order handed, then the run ends; the wallet it stopped in
// keeps what was read of it, and it and those after it are not reached. handed gets each run's wallets in order.
func cutAfter(view *chain, perRun int, handed *[]uuid.UUID) Reader {
	return func(ctx context.Context, wallets []Wallet) ([]Reading, error) {
		*handed = (*handed)[:0]
		var readings []Reading
		var unreached []uuid.UUID
		left := perRun
		for _, wallet := range wallets {
			*handed = append(*handed, wallet.DepositWalletID)
			for _, asset := range wallet.Assets {
				if left == 0 {
					unreached = append(unreached, wallet.DepositWalletID)
					break
				}
				left--
				read, err := view.read(ctx, []Wallet{{
					DepositWalletID: wallet.DepositWalletID, Address: wallet.Address, Assets: []Asset{asset}}})
				if err != nil {
					return nil, err
				}
				readings = append(readings, read...)
			}
		}
		if len(unreached) > 0 {
			return readings, &NotReached{Wallets: unreached}
		}
		return readings, nil
	}
}

// The wallet's assets whose latest pair was compared.
func (f *fixture) comparedAssets(t *testing.T, wallet uuid.UUID) int64 {
	t.Helper()
	var compared int64
	if err := f.db.Raw(`SELECT count(*) FROM deposit_balance_readings WHERE deposit_wallet_id = ? AND compared_at IS NOT NULL`,
		wallet).Row().Scan(&compared); err != nil {
		t.Fatal(err)
	}
	return compared
}

// A wallet wider than one run's reads, the native asset and seven tokens three a run: each run reads first the assets
// it read longest ago, never-read ones before all, so the wallet's sixteen readings take six runs and every pair is
// compared. Read in a fixed order, each run would read its first three again and never the rest.
func TestAWalletWiderThanARunResumesWhereTheLastRunStopped(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	for range 6 {
		f.addToken(t, "active", true)
	}
	const assets, perRun = 8, 3
	view := at(5, nil)
	var handed []uuid.UUID
	runs := 0
	for ; runs < 12 && f.comparedAssets(t, f.deposit) < assets; runs++ {
		if err := f.runReader(t, cutAfter(view, perRun, &handed)); err != nil {
			t.Fatalf("run %d: %v", runs+1, err)
		}
		f.age(t, "2 minutes")
	}
	if compared := f.comparedAssets(t, f.deposit); compared != assets || runs != (2*assets+perRun-1)/perRun {
		slices.SortFunc(view.assets, func(a, b uuid.UUID) int { return strings.Compare(a.String(), b.String()) })
		t.Fatalf("after %d runs %d of %d pairs compared and %d assets ever read; want every pair in %d runs",
			runs, compared, assets, len(slices.Compact(view.assets)), (2*assets+perRun-1)/perRun)
	}
	var failing int64
	if err := f.db.Raw(`SELECT count(*) FROM deposit_balance_read_failures WHERE failed_at IS NOT NULL`).
		Row().Scan(&failing); err != nil || failing != 0 {
		t.Fatalf("%d wallets charged with a failed read (%v), want none: a cut is no failure", failing, err)
	}
}

// A run that ends early keeps the wallets it read first, and those are the ones due longest: the cycle hands them over
// in the order it ranked them, not by id. Here the wallet due a day longer has the largest id.
func TestARunCutShortReadsTheWalletsDueLongestFirst(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 6)
	for index := range 20 {
		f.addDepositWalletWithID(t, uuid.MustParse(fmt.Sprintf("00000000-0000-4000-8000-%012x", index+1)),
			fmt.Sprintf("0x%040x", index+0x100), "completed")
	}
	oldest := f.addDepositWalletWithID(t, uuid.MustParse("ffffffff-ffff-4fff-bfff-ffffffffffff"),
		fmt.Sprintf("0x%040x", 0x999), "completed")
	// Every wallet read and paired, a day passes, and the largest id's readings are a day older still.
	for range 3 {
		f.mustRun(t, at(6, nil))
		f.age(t, "2 minutes")
	}
	f.age(t, "25 hours")
	testutil.MustExec(t, f.db, `UPDATE deposit_balance_readings SET read_at = read_at - interval '1 day'
		WHERE deposit_wallet_id = ?`, oldest)

	view := at(6, nil)
	var handed []uuid.UUID
	if err := f.runReader(t, cutAfter(view, 10, &handed)); err != nil {
		t.Fatal(err)
	}
	if len(handed) < 6 || handed[0] != oldest || !slices.Contains(view.reads, oldest) {
		t.Fatalf("the cycle handed %d wallets with the one due longest at index %d, and read it: %v; want it handed "+
			"and read first", len(handed), slices.Index(handed, oldest), slices.Contains(view.reads, oldest))
	}
}

// The check due longest ages from when it fell due: an asset never read from the latest of the address's walked
// history, the asset's listing and its request; a first reading a minute after it; one the chain moved at since 15
// minutes after it; any other a day after; a refused wallet 15 minutes after the refusal. None due is 0.
func TestTheOldestDueCheckAgesFromWhenItFellDue(t *testing.T) {
	f := seed(t)
	f.scanThrough(t, 9)
	waited := func(what string, want float64) {
		t.Helper()
		var by map[uuid.UUID]float64
		var err error
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			by, err = OldestDue(context.Background(), runtime)
		})
		got, listed := by[f.network]
		if err != nil || !listed || math.Abs(got-want) > 60 {
			t.Fatalf("%s: the oldest due check waited %.0f s (listed %v, %v), want about %.0f", what, got, listed, err,
				want)
		}
	}
	// An address made 10 hours ago, its history walked 3 hours ago.
	walked := uuid.New()
	testutil.MustExec(t, f.db, `
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path, created_at, updated_at)
		VALUES (?, '0x3333333333333333333333333333333333333333', ?, 900, 'm/44h/60h/0h/0/900', now(), now())`,
		walked, f.metaID)
	testutil.MustExec(t, f.db, `
		INSERT INTO deposit_wallets (
			id, blockchain_id, wallet_id, external_id, actual_address_type, address, status, requested_by,
			history_sync_status, history_sync_completed_at, created_at
		) VALUES (?, ?, ?, 'customer-walked', 'default', '0x3333333333333333333333333333333333333333', 'active',
		          'recon test', 'completed', now() - interval '3 hours', now() - interval '10 hours')`,
		walked, f.network, walked)
	// A token last changed (listed) and requested hours ago.
	listed := func(changed, requested string) {
		t.Helper()
		id, coin := uuid.New(), uuid.New()
		contract := "0x" + strings.ReplaceAll(id.String()+id.String(), "-", "")[:40]
		testutil.MustExec(t, f.db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Listed', 'LST')`, coin,
			"lst-"+id.String()[:8])
		testutil.MustExec(t, f.db, `
			INSERT INTO chain_assets (
				id, blockchain_id, asset_key, standard, amount_model, decimals, identity, registered_revision, coin_id,
				state, deposit_enabled, verified_position, created_at, updated_at
			) VALUES (?, ?, ?, 'evm_erc20', 'atomic_integer', 6, jsonb_build_object('contract_address', ?::text), 1, ?,
			          'active', true, 0, now() - interval '9 hours', now() - ?::interval)`,
			id, f.network, "evm_erc20:"+contract, contract, coin, changed)
		testutil.MustExec(t, f.db, `
			INSERT INTO deposit_wallet_requested_assets (deposit_wallet_id, blockchain_id, chain_asset_id, created_at)
			VALUES (?, ?, ?, now() - ?::interval)`, walked, f.network, id, requested)
	}
	listed("1 hour", "6 hours")
	waited("never read since the token's listing", 3600)
	listed("4 hours", "2 hours")
	waited("never read since the token's request", 2*3600)
	listed("4 hours", "5 hours")
	waited("never read since the history walk", 3*3600)

	view := at(8, nil)
	f.mustRun(t, view)
	waited("each asset read once, its partner not yet due", 0)
	f.age(t, "3 minutes")
	waited("each partner due a minute after its first reading", 2*60)
	f.mustRun(t, view)
	waited("every pair compared", 0)

	f.movement(t, 9, f.token, depositAddress, "1", true)
	f.age(t, "20 minutes")
	waited("a movement past the readings", 5*60)
	moved := at(9, map[uuid.UUID]string{f.token: "1"})
	f.mustRun(t, moved)
	f.age(t, "2 minutes")
	f.mustRun(t, moved)
	waited("every pair compared past the movement", 0)
	f.age(t, "25 hours")
	// The walked address was last read 22 minutes before the moved one.
	waited("the daily reading", 82*60)

	moved.failFor = map[uuid.UUID]bool{f.deposit: true, walked: true}
	if err := f.run(t, moved); err == nil {
		t.Fatal("the refused read was not reported")
	}
	waited("a refused wallet, its retry not yet due", 0)
	f.age(t, "20 minutes")
	waited("a refused wallet's retry", 5*60)
}
