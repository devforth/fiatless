package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/sqlfrag"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Another Tron network in the fixture's database whose ledger holds ledger TRX; its native asset.
func (f adoptionFixture) otherTronNetwork(t *testing.T, ledger string) uuid.UUID {
	t.Helper()
	coinID, chainID, networkID, accountID, auditID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	suffix := networkID.String()[:8]
	mustExec(t, f.db, `INSERT INTO coins (id, code, name, symbol) VALUES (?, ?, 'Tronix', 'TRX')`, coinID, "trx-"+suffix)
	mustExec(t, f.db, `INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Tron', 'TRX', ?, true)`, chainID, "tron-"+suffix, coinID)
	mustExec(t, f.db, `INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Tron headroom test', 'TRX', ?)`, networkID, chainID, string(models.TronTestnetNile))
	if err := provisioning.Seed(context.Background(), f.db, []provisioning.Network{{
		BlockchainID: networkID, Namespace: "tron", Reference: "0x94a9059e", NativeDecimals: 6,
		RequiredConfirmations: 20, ProvisioningReason: "tron headroom test", VerificationSource: "test",
	}}, "tron-headroom-test"); err != nil {
		t.Fatalf("provision the other network: %v", err)
	}
	native := provisioning.DeriveCanonicalAssetID(networkID, "native")
	mustExec(t, f.db, `INSERT INTO ledger_accounts (id, blockchain_id, chain_asset_id, metadata)
		VALUES (?, ?, ?, '{}'::jsonb)`, accountID, networkID, native)
	mustExec(t, f.db, `
		INSERT INTO audit_events (id, actor_type, actor_id, action, target_type, target_id, metadata, occurred_at,
			created_at)
		VALUES (?, 'system', 'tron-headroom-test', 'tron.balance.seed', 'ledger_account', ?, '{}'::jsonb, now(), now())`,
		auditID, accountID.String())
	mustExec(t, f.db, `
		INSERT INTO ledger_postings (id, ledger_account_id, blockchain_id, chain_asset_id, direction, amount, role,
			source_type, audit_event_id, created_by, effective_at, created_at)
		VALUES (?, ?, ?, ?, 'credit', ?::numeric, 'adjustment', 'operator_adjustment', ?, 'tron-headroom-test', now(),
			now())`, uuid.New(), accountID, networkID, native, ledger, auditID)
	return native
}

// A queued payout or gas top-up of asset, holding nothing; due now unless parked. Written with the guards off.
func (f adoptionFixture) queuedMove(t *testing.T, asset uuid.UUID, kind, amount string, due bool) uuid.UUID {
	t.Helper()
	id := uuid.New()
	var external *string
	if kind == "payout" {
		external = new(id.String())
	}
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `
			INSERT INTO withdrawals (id, blockchain_id, chain_asset_id, kind, amount, destination_type,
				destination_address, fee_policy, status, next_attempt_at, requested_by, external_id, created_at,
				updated_at)
			SELECT ?, asset.blockchain_id, asset.id, ?, ?::numeric, 'address',
			       (SELECT destination_address FROM withdrawals WHERE id = ?), 'normal', 'queued',
			       clock_timestamp() + CASE WHEN ? THEN interval '0 seconds' ELSE interval '1 hour' END,
			       'tron-headroom-test', ?, clock_timestamp(), clock_timestamp()
			  FROM chain_assets AS asset WHERE asset.id = ?`, id, kind, amount, f.withdrawalID, due, external, asset)
	})
	return id
}

// The queued moves of the read assets the gate holds back with this reading, and those their headroom names.
func (f adoptionFixture) heldBackAndNamed(t *testing.T, reading TreasuryReading, fee *big.Int) (gate, named []string) {
	t.Helper()
	assets := make([]uuid.UUID, 0, len(reading.Balances))
	for id := range reading.Balances {
		assets = append(assets, id)
	}
	if err := f.db.Raw(`
		SELECT candidate.id::text FROM withdrawals AS candidate
		 WHERE candidate.status = 'queued' AND candidate.kind <> 'sweep' AND candidate.chain_asset_id IN ?
		   AND `+treasuryHeldBack(reading, fee)+` ORDER BY 1`, assets).Scan(&gate).Error; err != nil {
		t.Fatalf("read what the gate holds back: %v", err)
	}
	return gate, f.named(t, assets)
}

// The queued moves of assets their headroom names as waiting for treasury funds.
func (f adoptionFixture) named(t *testing.T, assets []uuid.UUID) []string {
	t.Helper()
	var named []string
	if err := f.db.Raw(`SELECT w.id::text FROM withdrawals AS w
		 WHERE w.status = 'queued' AND w.chain_asset_id IN ? AND `+sqlfrag.TreasuryShort("w")+` ORDER BY 1`,
		assets).Scan(&named).Error; err != nil {
		t.Fatalf("read what the headroom names: %v", err)
	}
	return named
}

// For every queued payout or gas top-up that holds nothing, of an asset the reading saw, on either network: the gate
// holds it back exactly when its asset's headroom names it, one sun either side of every bound, with holds in flight on
// both assets. Readings follow one another on the same rows, as a lane's cycles do.
func TestTheTronHeadroomNamesExactlyThePayoutsTheGateHoldsBack(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	token := f.seedTRC20Payout(t)
	other := f.otherTronNetwork(t, "50")
	// Holds the treasury pays: 5 sun of TRX (two principals, three fees) and one USDT unit.
	f.inFlight(t, f.withdrawalID, 2)
	f.inFlight(t, token.withdrawalID, 1)
	for _, amount := range []string{"0.000001", "48.899994", "48.899995", "48.899996", "98.899994", "98.899995",
		"98.899996"} {
		f.queuedMove(t, f.assetID, "payout", amount, true)
	}
	for _, amount := range []string{"0.000001", "99.999998", "99.999999", "100", "999.999998", "999.999999", "1000"} {
		f.queuedMove(t, token.assetID, "payout", amount, true)
	}
	for _, amount := range []string{"8.899999", "8.9", "8.900001", "48.899999", "48.9", "48.900001"} {
		f.queuedMove(t, other, "payout", amount, true)
	}
	topUp := f.queuedMove(t, f.assetID, "gas_top_up", "48.899996", true)
	notDue := f.queuedMove(t, f.assetID, "payout", "48.899996", false)
	wallet, deposit := f.depositWallet(t, 21)
	sweep := f.sweep(t, f.db, sweepRow{asset: f.assetID, wallet: wallet, address: deposit, amount: "48.899996",
		maxFee: nativeSweepCapSun})

	fee := big.NewInt(treasuryMaximumFeeSun)
	read := func(trx, tokens, otherTRX int64, tokenRead bool) TreasuryReading {
		balances := map[uuid.UUID]*big.Int{f.assetID: big.NewInt(trx), other: big.NewInt(otherTRX)}
		if tokenRead {
			balances[token.assetID] = big.NewInt(tokens)
		}
		return TreasuryReading{Balances: balances}
	}
	compare := func(name string, reading TreasuryReading, wantHeld bool) []string {
		t.Helper()
		if err := f.store.recordTreasuryHeadroom(context.Background(), reading, fee); err != nil {
			t.Fatalf("%s: record: %v", name, err)
		}
		gate, named := f.heldBackAndNamed(t, reading, fee)
		if !slices.Equal(gate, named) {
			t.Fatalf("%s: the gate holds back %v, the headroom names %v", name, gate, named)
		}
		if wantHeld != (len(gate) > 0) {
			t.Fatalf("%s: the gate holds back %d, want some: %v", name, len(gate), wantHeld)
		}
		return named
	}
	both := read(50_000_000, 100_000_000, 10_000_000, true)
	named := compare("both funded", both, true)
	if !slices.Contains(named, topUp.String()) || !slices.Contains(named, notDue.String()) ||
		f.short(t, sweep) {
		t.Fatalf("a gas top-up and a payout not yet due are named %v and %v, a sweep %v: want both and never it",
			slices.Contains(named, topUp.String()), slices.Contains(named, notDue.String()), f.short(t, sweep))
	}
	compare("token empty", read(50_000_000, 0, 10_000_000, true), true)
	tokenEmpty := f.named(t, []uuid.UUID{token.assetID})
	compare("token unread", read(50_000_000, 0, 10_000_000, false), true)
	// An unread asset keeps its last reading's row until it is 5 minutes old, as its payouts' marks used to.
	if got := f.named(t, []uuid.UUID{token.assetID}); len(got) == 0 || !slices.Equal(got, tokenEmpty) {
		t.Fatalf("the unread token names %v, want its last reading's %v", got, tokenEmpty)
	}
	compare("gas short", read(1_000_000, 100_000_000, 1_000_000, true), true)
	compare("gas exactly one fee past its holds", read(1_100_005, 100_000_000, 1_100_000, true), true)
	compare("gas one sun short", read(1_100_004, 100_000_000, 1_099_999, true), true)
	compare("plenty", read(1_000_000_000_000, 1_000_000_000_000, 1_000_000_000_000, true), false)
	// The ledger covers the fee exactly past its holds, then one sun less: a token is covered only beside its fee.
	f.setLedger(t, f.assetID, "1.100005")
	compare("TRX ledger exactly one fee past its holds", both, true)
	f.setLedger(t, f.assetID, "1.100004")
	compare("TRX ledger one sun short", both, true)

	mustExec(t, f.db, `UPDATE treasury_payout_headroom SET read_at = clock_timestamp() - interval '5 minutes 1 second'`)
	if got := f.named(t, []uuid.UUID{f.assetID, token.assetID, other}); len(got) != 0 {
		t.Fatalf("rows older than 5 minutes name %v, want none", got)
	}
}

// A payout back in the queue with its own holds (a send not yet proven absent) is gated on everyone else's holds, while
// its asset's headroom takes all of them: it can read as waiting for funds its gate would claim it with. Rare and short;
// no money depends on it.
func TestAQueuedTronPayoutWithItsOwnHoldsReadsItsAssetsHeadroom(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	f.hold(t, f.withdrawalID, f.assetID, "principal", "2.5")
	f.hold(t, f.withdrawalID, f.assetID, "network_fee", "1.1")
	fee := big.NewInt(treasuryMaximumFeeSun)
	exactly := TreasuryReading{Balances: map[uuid.UUID]*big.Int{f.assetID: big.NewInt(nativePayoutSun +
		treasuryMaximumFeeSun)}}
	if err := f.store.recordTreasuryHeadroom(context.Background(), exactly, fee); err != nil {
		t.Fatal(err)
	}
	gate, named := f.heldBackAndNamed(t, exactly, fee)
	if len(gate) != 0 || !slices.Equal(named, []string{f.withdrawalID.String()}) {
		t.Fatalf("the gate holds back %v and the headroom names %v, want none and the payout", gate, named)
	}
}

// The payouts the transaction has updated.
func payoutUpdates(t *testing.T, tx *gorm.DB) int64 {
	t.Helper()
	var updated int64
	if err := tx.Raw(`SELECT COALESCE(sum(n_tup_upd), 0) FROM pg_stat_xact_user_tables WHERE relname = 'withdrawals'`).
		Row().Scan(&updated); err != nil {
		t.Fatalf("count the transaction's payout updates: %v", err)
	}
	return updated
}

// A cycle behind USDT payouts the treasury cannot fund writes one row per read asset and no payout, and reads no more
// holds behind 220 of them than behind 20; its rows name them all.
func TestTheTronHeadroomRecordWritesNoPayoutWhateverTheQueue(t *testing.T) {
	t.Parallel()
	const holders, small, large = 50, 20, 220
	f := newAdoptionFixture(t)
	token, node := f.usdtPayout(t, nil)
	// Priced inside this worker's fee limit.
	node.tokens, node.energy = 0, nil
	f.inFlight(t, token.withdrawalID, holders)
	f.queueLike(t, token.withdrawalID, small-1)
	cycle := func(queued int) int64 {
		var read int64
		// Rolled back, so each queue is recorded from scratch.
		_ = f.db.Transaction(func(tx *gorm.DB) error {
			store, err := NewStore(tx)
			if err != nil {
				t.Fatal(err)
			}
			before, updatedBefore := testutil.RowsRead(t, tx, "withdrawal_reservations"), payoutUpdates(t, tx)
			if err := f.treasuryWorker(t, store, node).ProcessNext(context.Background()); err != nil {
				t.Fatalf("a cycle behind %d payouts: %v", queued, err)
			}
			read = testutil.RowsRead(t, tx, "withdrawal_reservations") - before
			updated := payoutUpdates(t, tx) - updatedBefore
			var rows, named int
			if err := tx.Raw(`SELECT count(*) FROM treasury_payout_headroom`).Scan(&rows).Error; err != nil {
				t.Fatal(err)
			}
			if err := tx.Raw(`SELECT count(*) FROM withdrawals AS w WHERE w.status = 'queued'
				AND w.chain_asset_id = ? AND `+sqlfrag.TreasuryShort("w"), token.assetID).Scan(&named).Error; err != nil {
				t.Fatal(err)
			}
			if updated != 0 || rows != 2 || named != queued {
				t.Fatalf("behind %d payouts the cycle updated %d payouts and wrote %d rows naming %d, want 0, 2 and "+
					"all", queued, updated, rows, named)
			}
			return errors.New("rolled back")
		})
		t.Logf("the cycle behind %d payouts read %d holds", queued, read)
		return read
	}
	behindSmall := cycle(small)
	f.queueLike(t, token.withdrawalID, large-small)
	if grown := cycle(large) - behindSmall; grown >= large-small {
		t.Fatalf("200 more payouts read %d more holds: the cycle reads holds per payout", grown)
	}
}

// The record reads each payout in flight twice: once as what the treasury still pays, once as what its ledger owes.
func TestTheTronHeadroomRecordReadsEachHeldTotalOnce(t *testing.T) {
	t.Parallel()
	const holders = 500
	f := newAdoptionFixture(t)
	token, _ := f.usdtPayout(t, nil)
	f.inFlight(t, token.withdrawalID, holders)
	// Without statistics the planner may walk every payout for each hold.
	mustExec(t, f.db, `ANALYZE withdrawals, withdrawal_reservations`)
	if err := f.db.Transaction(func(tx *gorm.DB) error {
		store, err := NewStore(tx)
		if err != nil {
			return err
		}
		before := testutil.RowsRead(t, tx, "withdrawals")
		if err := store.recordTreasuryHeadroom(context.Background(), TreasuryReading{Balances: map[uuid.UUID]*big.Int{
			f.assetID: big.NewInt(plentySun), token.assetID: big.NewInt(0),
		}}, big.NewInt(treasuryMaximumFeeSun)); err != nil {
			return err
		}
		if read := testutil.RowsRead(t, tx, "withdrawals") - before; read < 2*holders || read > 5*holders/2 {
			t.Errorf("the record read %d payouts of %d in flight, want each twice", read, holders)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
}

// Another session holds a payout the treasury cannot fund: the cycle names it and goes on without waiting for its lock.
func TestTheTronHeadroomRecordDoesNotWaitOnALockedPayout(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	locker := f.db.Begin()
	t.Cleanup(func() { locker.Rollback() })
	if err := locker.Exec(`SELECT 1 FROM withdrawals WHERE id = ? FOR UPDATE`, f.withdrawalID).Error; err != nil {
		t.Fatal(err)
	}
	node := &treasuryNode{trx: treasuryMaximumFeeSun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		if err := worker.ProcessNext(ctx); err != nil {
			t.Fatalf("a cycle beside a locked payout: %v", err)
		}
	})
	if !f.short(t, f.withdrawalID) || node.sent != 0 {
		t.Fatalf("the locked payout is named %v and %d sent, want named and none", f.short(t, f.withdrawalID), node.sent)
	}
}

// The payout's waiting_reason as the merchant API reads it; "" for none.
func (f adoptionFixture) waitingReason(t *testing.T, withdrawalID uuid.UUID) string {
	t.Helper()
	var reason string
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		store, err := repositories.NewSQLExternalAPIStore(runtime, f.networks(), nil, nil)
		if err != nil {
			t.Fatal(err)
		}
		shown, err := store.GetWithdrawal(t.Context(), withdrawalID)
		if err != nil {
			t.Fatal(err)
		}
		if shown.WaitingReason != nil {
			reason = string(*shown.WaitingReason)
		}
	})
	return reason
}

// Payouts the treasury cannot fund are named in the cycle that sends a smaller one, and the cycle after a refill ends
// the name before their own claims. One its own last check found short keeps that reason until its next turn.
func TestATronShortageIsNamedWhileSmallerPayoutsGoOutAndARefillEndsItTheNextCycle(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	large := []uuid.UUID{f.seedPayout(t, f.assetID, "20"), f.seedPayout(t, f.assetID, "20")}
	fenced := f.seedPayout(t, f.assetID, "20")
	// As the fence's deferClaim leaves it: unclaimed, its attempt refunded, due after the retry delay.
	mustExec(t, f.db, `UPDATE withdrawals SET last_error = ?, last_error_at = clock_timestamp(),
		next_attempt_at = clock_timestamp() + interval '1 hour' WHERE id = ?`, treasuryHeldBackCode, fenced)
	node := &treasuryNode{trx: 10_000_000}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		f.cycle(t, worker, 1)
		if node.sent != 1 {
			t.Fatalf("sent %d, want the payout the treasury can fund", node.sent)
		}
		for _, id := range large {
			if reason := f.waitingReason(t, id); reason != "treasury_underfunded" {
				t.Fatalf("beside a payout going out, a 20 TRX one waits for %q, want treasury_underfunded", reason)
			}
		}
		node.trx = 200_000_000
		f.cycle(t, worker, 1)
		if node.sent != 2 || f.short(t, large[1]) || f.waitingReason(t, large[1]) != "" {
			t.Fatalf("after a refill: sent %d, the second 20 TRX payout named %v and waits for %q, want 2 and none",
				node.sent, f.short(t, large[1]), f.waitingReason(t, large[1]))
		}
		if reason := f.waitingReason(t, fenced); reason != "treasury_underfunded" {
			t.Fatalf("the payout its own check found short waits for %q until its next turn", reason)
		}
		mustExec(t, f.db, `UPDATE withdrawals SET next_attempt_at = clock_timestamp() WHERE id = ?`, fenced)
		f.cycle(t, worker, 2)
	})
	if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`, fenced); got != "broadcast" || node.sent != 4 {
		t.Fatalf("the payout its check found short is %s after its turn (sent %d), want broadcast", got, node.sent)
	}
}

// A record the database refuses is the cycle's error, never its claim's: a payout the treasury can fund still goes out.
func TestATronPayoutGoesOutWhenItsTreasuryReadingCannotBeRecorded(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	mustExec(t, f.db, `REVOKE INSERT, UPDATE ON treasury_payout_headroom FROM fiatless_runtime`)
	node := &treasuryNode{trx: plentySun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		testutil.RequireRefusal(t, worker.ProcessNext(context.Background()), "42501", "treasury_payout_headroom",
			"a cycle whose record the database refused")
	})
	f.assertPaid(t, f.withdrawalID, node)
}

// The headroom only names waits: a row saying the treasury funds everything, which the lane cannot restate, releases
// nothing the node's reading holds back.
func TestATronHeadroomRowNeverReleasesAPayout(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	mustExec(t, f.db, `INSERT INTO treasury_payout_headroom (blockchain_id, chain_asset_id, fundable, covered)
		SELECT blockchain_id, chain_asset_id, 1000000, 1000000 FROM withdrawals WHERE id = ?`, f.withdrawalID)
	mustExec(t, f.db, `REVOKE INSERT, UPDATE ON treasury_payout_headroom FROM fiatless_runtime`)
	node := &treasuryNode{trx: treasuryMaximumFeeSun}
	f.asRuntime(t, node, func(_ *Store, worker *Worker) {
		testutil.RequireRefusal(t, worker.ProcessNext(context.Background()), "42501", "treasury_payout_headroom",
			"a cycle whose record the database refused")
	})
	if got := f.text(t, `SELECT status || '/' || attempt_count || '/' || COALESCE(last_error, '-')
		FROM withdrawals WHERE id = ?`, f.withdrawalID); got != "queued/0/-" || node.sent != 0 {
		t.Fatalf("beside a headroom row funding everything the payout is %s and sent %d times, want queued/0/- and "+
			"never", got, node.sent)
	}
}

// Two replicas record one asset: the later waits on the row the first holds, then its reading stands whole.
func TestTwoTronReplicasRecordingOneAssetSerializeOnItsRow(t *testing.T) {
	t.Parallel()
	f := newAdoptionFixture(t)
	token := f.seedTRC20Payout(t)
	fee := big.NewInt(treasuryMaximumFeeSun)
	reading := func(trx, tokens int64) TreasuryReading {
		return TreasuryReading{Balances: map[uuid.UUID]*big.Int{f.assetID: big.NewInt(trx),
			token.assetID: big.NewInt(tokens)}}
	}
	first := f.db.Begin()
	t.Cleanup(func() { first.Rollback() })
	firstStore, err := NewStore(first)
	if err != nil {
		t.Fatal(err)
	}
	if err := firstStore.recordTreasuryHeadroom(context.Background(), reading(10_000_000, 5_000_000), fee); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- f.store.recordTreasuryHeadroom(context.Background(), reading(20_000_000, 7_000_000), fee)
	}()
	waited := false
	for deadline := time.Now().Add(10 * time.Second); !waited && time.Now().Before(deadline); {
		waited = f.scalar(t, `SELECT count(*) FROM pg_stat_activity WHERE datname = current_database()
			AND wait_event_type = 'Lock' AND query LIKE '%treasury_payout_headroom%'`) > 0
		time.Sleep(20 * time.Millisecond)
	}
	if err := first.Commit().Error; err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil || !waited {
		t.Fatalf("the second replica's record = %v, seen waiting on the first's row: %v", err, waited)
	}
	if got := f.text(t, `SELECT string_agg(trim_scale(fundable)::text, ',' ORDER BY chain_asset_id = ?)
		FROM treasury_payout_headroom`, token.assetID); got != "18.9,7" {
		t.Fatalf("fundable TRX,USDT = %s, want the second reading whole: 18.9,7", got)
	}
}

// Replicas recording the same assets at once never deadlock, and each reading lands whole on both rows.
func TestTronReplicasRecordingTheSameAssetsNeverDeadlock(t *testing.T) {
	t.Parallel()
	const replicas, rounds = 4, 40
	f := newAdoptionFixture(t)
	token := f.seedTRC20Payout(t)
	fee := big.NewInt(treasuryMaximumFeeSun)
	var wait sync.WaitGroup
	failed := make(chan error, replicas*rounds)
	for replica := range replicas {
		wait.Go(func() {
			for round := range rounds {
				sun := int64(10_000_000 + replica*rounds + round)
				// The token balance is the TRX one: a row pair from one reading differs by the fee.
				if err := f.store.recordTreasuryHeadroom(context.Background(), TreasuryReading{
					Balances: map[uuid.UUID]*big.Int{f.assetID: big.NewInt(sun), token.assetID: big.NewInt(sun)},
				}, fee); err != nil {
					failed <- fmt.Errorf("replica %d round %d: %w", replica, round, err)
				}
			}
		})
	}
	wait.Wait()
	close(failed)
	for err := range failed {
		t.Fatal(err)
	}
	if got := f.text(t, `SELECT trim_scale(max(fundable) - min(fundable))::text FROM treasury_payout_headroom`); got !=
		"1.1" {
		t.Fatalf("the token's and TRX's fundable differ by %s, want the fee: a pair from two readings", got)
	}
}
