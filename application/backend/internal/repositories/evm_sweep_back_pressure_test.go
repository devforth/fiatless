package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const drainFenceSQL = `
	UPDATE chain_sync_checkpoints
	   SET scanner_stale = true, scanner_lag = NULL, last_error = 'reorg_projection_pending'
	 WHERE id = ?`

// The scanner's back-pressure, as a lane reads it: fenced for a reorg, or as many blocks behind as the count.
func (f *drainFixture) fence(t *testing.T) {
	t.Helper()
	if err := f.db.Exec(drainFenceSQL, f.checkpointID).Error; err != nil {
		t.Fatal(err)
	}
}

func (f *drainFixture) fallBehind(t *testing.T) {
	t.Helper()
	if err := f.db.Exec(`
		UPDATE chain_sync_checkpoints SET scanner_lag = ?, observed_position = next_position - 1 + ? WHERE id = ?`,
		drainRequired, drainRequired, f.checkpointID).Error; err != nil {
		t.Fatal(err)
	}
}

// The scanner's tip at position, lag blocks behind its node: blocks above it orphaned, as a rewind leaves them, and
// blocks up to it canonical, as when the fork was the node's after all.
func (f *drainFixture) tipAt(position, lag int64) error {
	return f.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`UPDATE chain_blocks SET status = 'orphaned', updated_at = clock_timestamp()
			WHERE blockchain_id = ? AND position > ? AND status = 'canonical'`,
			f.asset.BlockchainID, position).Error; err != nil {
			return err
		}
		if err := tx.Exec(`UPDATE chain_blocks SET status = 'canonical', updated_at = clock_timestamp()
			WHERE blockchain_id = ? AND position <= ? AND status = 'orphaned'`,
			f.asset.BlockchainID, position).Error; err != nil {
			return err
		}
		moved := tx.Exec(`
			UPDATE chain_sync_checkpoints AS checkpoint
			   SET next_position = block.position + 1, last_block_id = block.id, last_block_hash = block.block_hash,
			       version = checkpoint.version + 1, scanner_lag = ?, updated_at = clock_timestamp()
			  FROM chain_blocks AS block
			 WHERE checkpoint.id = ? AND block.blockchain_id = checkpoint.blockchain_id
			   AND block.position = ? AND block.status = 'canonical'`, lag, f.checkpointID, position)
		if moved.Error == nil && moved.RowsAffected != 1 {
			return fmt.Errorf("no canonical block at %d for the scanner's tip", position)
		}
		return moved.Error
	})
}

func (f *drainFixture) tip(t *testing.T) int64 {
	t.Helper()
	return f.scalar(t, `SELECT next_position - 1 FROM chain_sync_checkpoints WHERE id = ?`, f.checkpointID)
}

const drainChargedItems = `
	SELECT count(*) FROM evm_sweep_items
	 WHERE blockchain_id = ? AND (attempt_count > 0 OR last_attempt_at IS NOT NULL OR failure_code IS NOT NULL)`

func (f *drainFixture) heal(t *testing.T) {
	t.Helper()
	if err := f.db.Exec(`
		UPDATE chain_sync_checkpoints
		   SET scanner_stale = false, scanner_lag = 0, observed_position = next_position - 1, last_error = NULL
		 WHERE id = ?`, f.checkpointID).Error; err != nil {
		t.Fatal(err)
	}
}

// Queues and plans both assets' sessions while the scanner is healthy.
func (f *drainFixture) planAll(t *testing.T) {
	t.Helper()
	ctx := context.Background()
	for range 4 {
		if err := f.sweeps.QueueSessions(ctx); err != nil {
			t.Fatal(err)
		}
		if err := f.sweeps.PlanNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if f.itemStatus(t, f.nativeWallet.ID, f.asset.NativeAssetID) != "queued" ||
		f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID) != "queued" {
		t.Fatal("planning did not enrol both funded wallets")
	}
}

// The newest item of a wallet and asset.
func (f *drainFixture) itemStatus(t *testing.T, walletID, assetID uuid.UUID) string {
	t.Helper()
	var status string
	if err := f.db.Raw(`
		SELECT status FROM evm_sweep_items WHERE deposit_wallet_id = ? AND chain_asset_id = ?
		 ORDER BY created_at DESC, id LIMIT 1`, walletID, assetID).Scan(&status).Error; err != nil {
		t.Fatal(err)
	}
	return status
}

// Both funded wallets' items stay queued: back-pressure neither reserves nor skips them.
func (f *drainFixture) bothQueued(t *testing.T) bool {
	t.Helper()
	return f.itemStatus(t, f.nativeWallet.ID, f.asset.NativeAssetID) == "queued" &&
		f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID) == "queued"
}

// A scanner past the count holds every wallet back before it is tried; one that fences while a wallet is observed or
// planned refuses that step, named in the log and not failed. None spends the wallet's attempt, and the wallet
// reserves once the scanner is back.
func TestTheScannersBackPressureSpendsNoSweepItemAttempt(t *testing.T) {
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	ctx := context.Background()
	f.planAll(t)

	f.fallBehind(t)
	if err := f.sweeps.ReserveNext(ctx); err != nil {
		t.Fatalf("a wallet was tried while the scanner was as far behind as the count: %v", err)
	}
	for _, step := range []string{drainBalanceRead, drainGasEstimate} {
		f.heal(t)
		fired := false
		f.world.OnNext(step, func() { fired = true; f.fence(t) })
		logs := captureSweepLaneLog(t)
		// A wallet with nothing to sweep is skipped before any estimate; tick until one gets that far.
		var err error
		for tick := 0; tick < 6 && !fired; tick++ {
			if err = f.sweeps.ReserveNext(ctx); !fired && err != nil {
				t.Fatalf("tick %d before the %s: %v", tick, step, err)
			}
		}
		if !fired || err != nil || !f.bothQueued(t) {
			t.Fatalf("a %s the scanner fenced (reached: %t) returned %v, want nil with both items queued:\n%s",
				step, fired, err, f.sweepReport(t))
		}
		if gaveUp := `msg="an EVM sweep gave up waiting for the scanner this tick" network_id=` +
			f.asset.BlockchainID.String() + ` gate=scanner_stale required=12 last_error=reorg_projection_pending`; !strings.Contains(logs.String(), gaveUp) {
			t.Fatalf("the fenced %s was not named at INFO as %q:\n%s", step, gaveUp, logs.String())
		}
		if charged := f.scalar(t, `
			SELECT count(*) FROM evm_sweep_items
			 WHERE blockchain_id = ? AND (attempt_count > 0 OR last_attempt_at IS NOT NULL OR failure_code IS NOT NULL)`,
			f.asset.BlockchainID); charged != 0 {
			t.Fatalf("%d sweep items were charged for the scanner's fence at a %s", charged, step)
		}
	}

	f.heal(t)
	for range 4 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatalf("reserve once the scanner is back: %v", err)
		}
	}
	if status := f.itemStatus(t, f.nativeWallet.ID, f.asset.NativeAssetID); status != "reserved" {
		t.Fatalf("the native wallet's item is %s once the scanner is back, want reserved", status)
	}
}

// Back-pressure planned nothing: the page ends its lease and refunds the claim, so the next claim does the work.
func TestAPlanningPageTheScannerHoldsBackRefundsItsClaim(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	ctx := context.Background()
	if err := f.sweeps.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	store, err := evmsweep.NewStore(f.db, sweepPolicySet(t, f.asset))
	if err != nil {
		t.Fatal(err)
	}
	networks := []uuid.UUID{f.asset.BlockchainID}
	lease, err := store.ClaimPlanningForNetworks(ctx, "planning-test", time.Minute, networks)
	if err != nil || lease == nil || lease.AttemptCount != 1 {
		t.Fatalf("claim a planning lease = %+v, %v", lease, err)
	}
	f.fallBehind(t)
	if _, err := store.AdvancePlanningPage(ctx, *lease, 100); !errors.Is(err, evmsweep.ErrCheckpointUnavailable) {
		t.Fatalf("a page under a scanner past the count returned %v, want %v", err, evmsweep.ErrCheckpointUnavailable)
	}
	var session struct {
		Status   string  `gorm:"column:status"`
		Attempts int     `gorm:"column:attempt_count"`
		Owner    *string `gorm:"column:lease_owner"`
	}
	if err := f.db.Raw(`SELECT status, attempt_count, lease_owner FROM evm_sweep_sessions WHERE id = ?`,
		lease.SessionID).Scan(&session).Error; err != nil {
		t.Fatal(err)
	}
	if session.Status != "queued" || session.Attempts != 0 || session.Owner != nil {
		t.Fatalf("the held-back session = %+v, want queued with its claim refunded and no lease", session)
	}

	f.heal(t)
	again, err := store.ClaimPlanningForNetworks(ctx, "planning-test", time.Minute, networks)
	if err != nil || again == nil || again.SessionID != lease.SessionID || again.AttemptCount != 1 {
		t.Fatalf("claim the session again = %+v, %v", again, err)
	}
	if page, err := store.AdvancePlanningPage(ctx, *again, 100); err != nil || !page.Completed {
		t.Fatalf("plan once the scanner is back = %+v, %v", page, err)
	}
}

// The scanner already past the count when the planning claim runs: its own gate holds every session back, which the
// tick names as the locked check does, claiming and charging nothing. A tick with nothing due names nothing.
func TestAPlanningClaimTheScannerHoldsBackIsNamed(t *testing.T) {
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	ctx := context.Background()
	named := `msg="EVM sweep planning waits for the scanner; the next tick plans" network_id=` +
		f.asset.BlockchainID.String() + ` gate=scanner_lag required=12 scanner_lag=12`
	f.fallBehind(t)
	logs := captureSweepLaneLog(t)
	if err := f.sweeps.PlanNext(ctx); err != nil || strings.Contains(logs.String(), "waits for the scanner") {
		t.Fatalf("a tick with no session due returned %v and logged:\n%s", err, logs.String())
	}
	f.heal(t)
	if err := f.sweeps.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	f.fallBehind(t)
	err := f.sweeps.PlanNext(ctx)
	held := f.scalar(t, `SELECT count(*) FROM evm_sweep_sessions
		WHERE blockchain_id = ? AND (status <> 'queued' OR attempt_count <> 0 OR lease_fencing_token <> 0)`,
		f.asset.BlockchainID)
	if err != nil || held != 0 || !strings.Contains(logs.String(), named) {
		t.Fatalf("PlanNext returned %v with %d sessions claimed, want nil, none and %q:\n%s",
			err, held, named, logs.String())
	}
}

// The scanner falls past the count after a planning claim passed its gate: the page refunds the claim, and the tick
// is named, not failed, so three such ticks no longer take every replica out of rotation.
func TestAPlanningTickTheScannerHoldsBackIsNamedNotFailed(t *testing.T) {
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	ctx := context.Background()
	if err := f.sweeps.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	// Inside the claim's transaction, after its own checkpoint check: it commits with the claim.
	testutil.MustExec(t, f.db, fmt.Sprintf(`
		CREATE FUNCTION public.fall_behind_on_claim() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
		SET search_path = public AS $$
		BEGIN
			UPDATE chain_sync_checkpoints SET scanner_lag = %[1]d, observed_position = next_position - 1 + %[1]d
			 WHERE id = '%[2]s';
			RETURN NEW;
		END $$`, drainRequired, f.checkpointID))
	testutil.MustExec(t, f.db, `CREATE TRIGGER fall_behind_on_claim AFTER UPDATE OF status ON evm_sweep_sessions
		FOR EACH ROW WHEN (OLD.status = 'queued' AND NEW.status = 'planning')
		EXECUTE FUNCTION public.fall_behind_on_claim()`)
	logs := captureSweepLaneLog(t)
	err := f.sweeps.PlanNext(ctx)
	testutil.MustExec(t, f.db, `DROP TRIGGER fall_behind_on_claim ON evm_sweep_sessions`)
	held := f.scalar(t, `SELECT count(*) FROM evm_sweep_sessions
		WHERE blockchain_id = ? AND (status <> 'queued' OR attempt_count <> 0)`, f.asset.BlockchainID)
	named := `msg="EVM sweep planning waits for the scanner; the next tick plans" network_id=` +
		f.asset.BlockchainID.String() + ` gate=scanner_lag required=12 scanner_lag=12 session_id=`
	if err != nil || held != 0 || !strings.Contains(logs.String(), named) {
		t.Fatalf("PlanNext returned %v with %d sessions not queued and refunded, want nil, none and %q:\n%s",
			err, held, named, logs.String())
	}
}

// A leg claimed while the scanner was healthy, which then fences, waits under its own lease instead of letting it
// lapse and spending a second claim; it signs and sends once the scanner is back.
func TestAClaimedLegWaitsOutTheScannerUnderItsOwnLease(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	ctx := context.Background()
	f.planAll(t)
	for range 4 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatal(err)
		}
	}

	fenced := make(chan error, 1)
	f.world.OnNext(drainBalanceRead, func() { fenced <- f.db.Exec(drainFenceSQL, f.checkpointID).Error })
	done := make(chan error, 1)
	go func() { done <- f.sweeps.ProcessNext(ctx) }()
	select {
	case err := <-fenced:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("the leg was processed without reading its wallet: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("no leg was claimed")
	}
	select {
	case err := <-done:
		t.Fatalf("the claimed leg gave up at once (%v) instead of waiting under its lease", err)
	case <-time.After(time.Second):
	}
	if claimed := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'signing' AND attempt_count = 1`,
		f.asset.BlockchainID); claimed != 1 {
		t.Fatalf("%d legs hold their first claim while they wait, want 1", claimed)
	}

	f.heal(t)
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the leg after the scanner came back: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the waiting leg never resumed")
	}
	if sent := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'broadcast' AND attempt_count = 1`,
		f.asset.BlockchainID); sent != 1 || len(f.world.Sent()) != 1 {
		t.Fatalf("%d legs sent on their one claim and %d sends, want 1 and 1", sent, len(f.world.Sent()))
	}
}

// What the live stack held when the defect was found: a token item skipped after five charged attempts, and a native
// leg left in signing after five claims. The next round enrols the token wallet again, as the skip is the item's and
// the back-pressure never set the wallet aside; the leg, never signed, is claimed again. Both settle, no operator.
func TestSweepsTheBackPressureExhaustedComeBackWithoutAnOperator(t *testing.T) {
	f := newDrainFixture(t, 100*time.Millisecond, "FOR UPDATE")
	ctx := context.Background()
	f.planAll(t)
	for range 5 {
		if err := f.db.Exec(`
			UPDATE evm_sweep_items
			   SET attempt_count = attempt_count + 1, last_attempt_at = clock_timestamp(),
			       failure_code = 'planning_authority_unavailable', updated_at = clock_timestamp()
			 WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'queued'`,
			f.tokenWallet.ID, f.asset.TokenAssetID).Error; err != nil {
			t.Fatal(err)
		}
	}
	if err := f.db.Exec(`
		UPDATE evm_sweep_items SET status = 'skipped', skip_reason_code = 'reservation_attempts_exhausted',
		       updated_at = clock_timestamp()
		 WHERE deposit_wallet_id = ? AND chain_asset_id = ? AND status = 'queued'`,
		f.tokenWallet.ID, f.asset.TokenAssetID).Error; err != nil {
		t.Fatal(err)
	}
	for range 4 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	executions, err := evmsweep.NewExecutionStore(f.db, sweepPolicySet(t, f.asset), &drainResolver{t: t, db: f.db})
	if err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := executions.ClaimPreparation(ctx, "worker-before-the-fix", 50*time.Millisecond,
			[]uuid.UUID{f.asset.BlockchainID}); err != nil {
			t.Fatalf("leave the native leg's claim to lapse: %v", err)
		}
		time.Sleep(100 * time.Millisecond)
	}

	f.scanner.start()
	tally := f.run(2*time.Minute, nil, func() bool { return f.sweepsSettled(t) })
	f.scanner.halt()
	report := f.sweepReport(t) + "\ntask errors:\n" + tally.String()
	if !f.sweepsSettled(t) {
		t.Fatalf("the exhausted token wallet and the native leg did not come back:\n%s", report)
	}
	if got := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE blockchain_id = ? AND kind = 'native_transfer' AND status = 'settled' AND attempt_count = 6`,
		f.asset.BlockchainID); got != 1 {
		t.Fatalf("the native leg did not settle on the one claim after its five lapsed ones:\n%s", report)
	}
	if held := f.scalar(t, `
		SELECT (SELECT count(*) FROM lane_item_quarantine)
		     + (SELECT count(*) FROM evm_sweep_leg_executions WHERE status = 'operator_attention')`); held != 0 {
		t.Fatalf("%d set-asides or operator cases were left behind:\n%s", held, report)
	}
}

// A rewind inside the count lowers the reference below the block the reserved plans observed. No leg is claimed and
// nothing is charged or sent until the scanner passes its old reference again; then each leg settles on one claim.
func TestAShallowRewindClaimsNoLegUntilTheScannerPassesItsOldReference(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, 100*time.Millisecond, "FOR NO KEY UPDATE")
	// A short lease, so a leg claimed by mistake waits out at most half of it.
	config := evmsweep.SweepTaskConfig{
		Owner: "rewind-lane", LeaseDuration: 8 * time.Second, PlanningPageSize: 100, PollInterval: 20 * time.Millisecond,
	}.WorkerConfig()
	f.sweeps = newSweepWorkerWithConfig(t, f.db, f.asset, f.world, &drainResolver{t: t, db: f.db}, config)
	ctx := context.Background()
	f.planAll(t)
	for range 4 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if reserved := f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND status = 'reserved'`,
		f.asset.BlockchainID); reserved != 2 {
		t.Fatalf("%d items reserved before the rewind, want both funded wallets:\n%s", reserved, f.sweepReport(t))
	}

	tip := f.tip(t)
	if err := f.tipAt(tip-3, 3); err != nil {
		t.Fatal(err)
	}
	for range 6 {
		if err := f.sweeps.ProcessNext(ctx); err != nil {
			t.Fatalf("a leg under the rewind: %v", err)
		}
	}
	if legs := f.scalar(t, `SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ?`,
		f.asset.BlockchainID); legs != 0 || len(f.world.Sent()) != 0 {
		t.Fatalf("%d legs claimed and %d sent on evidence above the reference:\n%s", legs, len(f.world.Sent()),
			f.sweepReport(t))
	}

	if err := f.tipAt(tip, 0); err != nil {
		t.Fatal(err)
	}
	f.scanner.start()
	tally := f.run(2*time.Minute, nil, func() bool { return f.sweepsSettled(t) })
	f.scanner.halt()
	report := f.sweepReport(t) + "\ntask errors:\n" + tally.String()
	if !f.sweepsSettled(t) {
		t.Fatalf("the sweeps did not settle once the scanner passed its old tip:\n%s", report)
	}
	if sent, refused := len(f.world.Sent()), len(f.world.Refused()); sent != 3 || refused != 0 {
		t.Fatalf("%d sends and %d refused, want the three legs once each:\n%s", sent, refused, report)
	}
	if spent := f.scalar(t, `SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND attempt_count <> 1`,
		f.asset.BlockchainID) + f.scalar(t, drainChargedItems, f.asset.BlockchainID); spent != 0 {
		t.Fatalf("the rewind spent %d leg claims or item attempts:\n%s", spent, report)
	}
}

// The rewind between a wallet's observation and its plan leaves the observation above the reference: the plan waits
// instead of failing as stale, nothing is charged, and the wallet reserves once the scanner is back past it.
func TestAShallowRewindBetweenAnObservationAndItsPlanChargesNothing(t *testing.T) {
	for _, standard := range []string{"native", "token"} {
		t.Run(standard, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			ctx := context.Background()
			f.planAll(t)
			wallet, asset := f.nativeWallet, f.asset.NativeAssetID
			if standard == "token" {
				wallet, asset = f.tokenWallet, f.asset.TokenAssetID
			}
			tip := f.tip(t)
			fired, rewound := false, error(nil)
			f.world.OnNext(drainGasEstimate+" from "+strings.ToLower(*wallet.Address), func() {
				fired, rewound = true, f.tipAt(tip-3, 3)
			})
			logs := captureSweepLaneLog(t)
			var err error
			for tick := 0; tick < 8 && !fired; tick++ {
				if err = f.sweeps.ReserveNext(ctx); !fired && err != nil {
					t.Fatalf("tick %d before the plan: %v", tick, err)
				}
			}
			if rewound != nil {
				t.Fatal(rewound)
			}
			if status := f.itemStatus(t, wallet.ID, asset); !fired || err != nil || status != "queued" {
				t.Fatalf("a plan the rewind caught (reached: %t) returned %v with the item %s, want nil and queued",
					fired, err, status)
			}
			// Every scanner clause holds: the lane's own check of its evidence against the reference refused.
			if gate := "gate=none required=12 scanner_lag=3"; !strings.Contains(logs.String(), gate) {
				t.Fatalf("the rewind's refusal was not named %q:\n%s", gate, logs.String())
			}
			if charged := f.scalar(t, drainChargedItems, f.asset.BlockchainID); charged != 0 {
				t.Fatalf("%d items were charged for the rewind:\n%s", charged, f.sweepReport(t))
			}

			if err := f.tipAt(tip, 0); err != nil {
				t.Fatal(err)
			}
			for tick := 0; tick < 8 && f.itemStatus(t, wallet.ID, asset) != "reserved"; tick++ {
				if err := f.sweeps.ReserveNext(ctx); err != nil {
					t.Fatalf("reserve once the scanner is back: %v", err)
				}
			}
			if status := f.itemStatus(t, wallet.ID, asset); status != "reserved" ||
				f.scalar(t, drainChargedItems, f.asset.BlockchainID) != 0 {
				t.Fatalf("the wallet's item is %s once the scanner is back, want reserved and uncharged:\n%s", status,
					f.sweepReport(t))
			}
		})
	}
}

// A deposit confirmed while the wallet is read moves its confirmed balance under the observation: the tick refuses as
// back-pressure, nothing is charged, and the next tick observes the new balance and reserves.
func TestADepositConfirmedMidObservationChargesNothing(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	ctx := context.Background()
	f.planAll(t)
	// The node holds the deposit already; only its confirmation lands while the wallet is read.
	f.world.credit(drainDepositAt, drainAddress(*f.tokenWallet.Address), true, big.NewInt(1_000_000))
	fired := false
	f.world.OnNext("token "+drainBalanceRead+" of "+drainAddress(*f.tokenWallet.Address), func() {
		fired = true
		f.confirmDeposit(t, f.tokenWallet, f.asset.TokenAssetID, 6, "1")
	})
	var err error
	for tick := 0; tick < 8 && !fired; tick++ {
		if err = f.sweeps.ReserveNext(ctx); !fired && err != nil {
			t.Fatalf("tick %d before the wallet was read: %v", tick, err)
		}
	}
	if status := f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID); !fired || err != nil || status != "queued" {
		t.Fatalf("an observation a confirmation moved (reached: %t) returned %v with the item %s, want nil and queued",
			fired, err, status)
	}
	if charged := f.scalar(t, drainChargedItems, f.asset.BlockchainID); charged != 0 {
		t.Fatalf("%d items were charged for the confirmation:\n%s", charged, f.sweepReport(t))
	}
	for tick := 0; tick < 8 && f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID) != "reserved"; tick++ {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatalf("reserve on the next look: %v", err)
		}
	}
	if status := f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID); status != "reserved" ||
		f.scalar(t, drainChargedItems, f.asset.BlockchainID) != 0 {
		t.Fatalf("the wallet's item is %s, want reserved and uncharged:\n%s", status, f.sweepReport(t))
	}
}

// A deposit confirmed between a wallet's observation and its plan moves the balance under both; so does every look
// at the same block until the scanner moves. Each refusal is back-pressure, and the wallet reserves on a newer block.
func TestADepositConfirmedBetweenAnObservationAndItsPlanChargesNothing(t *testing.T) {
	t.Parallel()
	for _, standard := range []string{"native", "token"} {
		t.Run(standard, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			ctx := context.Background()
			f.planAll(t)
			wallet, asset, decimals := f.nativeWallet, f.asset.NativeAssetID, uint32(18)
			if standard == "token" {
				wallet, asset, decimals = f.tokenWallet, f.asset.TokenAssetID, 6
			}
			// The node holds the deposit already; only its confirmation lands while the plan is quoted.
			f.world.credit(drainDepositAt, drainAddress(*wallet.Address), standard == "token",
				new(big.Int).Exp(big.NewInt(10), big.NewInt(int64(decimals)), nil))
			fired := false
			f.world.OnNext(drainGasEstimate+" from "+drainAddress(*wallet.Address), func() {
				fired = true
				f.confirmDeposit(t, wallet, asset, decimals, "1")
			})
			var err error
			for tick := 0; tick < 8 && !fired; tick++ {
				if err = f.sweeps.ReserveNext(ctx); !fired && err != nil {
					t.Fatalf("tick %d before the plan: %v", tick, err)
				}
			}
			if status := f.itemStatus(t, wallet.ID, asset); !fired || err != nil || status != "queued" {
				t.Fatalf("a plan a confirmation moved (reached: %t) returned %v with the item %s, want nil and queued",
					fired, err, status)
			}
			for tick := 0; tick < 4; tick++ {
				if err := f.sweeps.ReserveNext(ctx); err != nil || f.itemStatus(t, wallet.ID, asset) != "queued" {
					t.Fatalf("a look at the same block after the confirmation returned %v, want back-pressure", err)
				}
			}
			if charged := f.scalar(t, drainChargedItems, f.asset.BlockchainID); charged != 0 {
				t.Fatalf("%d items were charged for the confirmation:\n%s", charged, f.sweepReport(t))
			}
			f.scanner.step(0, 0)
			for tick := 0; tick < 8 && f.itemStatus(t, wallet.ID, asset) != "reserved"; tick++ {
				if err := f.sweeps.ReserveNext(ctx); err != nil {
					t.Fatalf("reserve on a newer block: %v", err)
				}
			}
			if status := f.itemStatus(t, wallet.ID, asset); status != "reserved" ||
				f.scalar(t, drainChargedItems, f.asset.BlockchainID) != 0 {
				t.Fatalf("the wallet's item is %s, want reserved and uncharged:\n%s", status, f.sweepReport(t))
			}
		})
	}
}

// A scanner that advances after a leg's wallet is read, then rewinds inside the count after its nonce is read, leaves
// the nonce's block above the reference with no observation above it: the leg reads again under its own lease and
// sends on that one claim.
func TestANonceReadAboveARewoundReferenceWaitsUnderTheLegsOwnLease(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	ctx := context.Background()
	f.planAll(t)
	for range 4 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	tip := f.tip(t)
	f.world.OnNext(drainBalanceRead, func() {
		for range 3 {
			f.scanner.step(0, 0)
		}
	})
	var rewound error
	// Three blocks forward moved the reference past the wallet's look; one back leaves that look below it.
	f.world.OnNext(drainNonceRead, func() { rewound = f.tipAt(tip+1, 2) })
	err := f.sweeps.ProcessNext(ctx)
	if _, _, failures := f.scanner.counts(); len(failures) != 0 || rewound != nil {
		t.Fatalf("the scanner's moves failed: %v, %v", failures, rewound)
	}
	if f.tip(t) != tip+1 {
		t.Fatalf("premise: the scanner's tip is %d, want the rewind's %d", f.tip(t), tip+1)
	}
	if err != nil {
		t.Fatalf("the leg whose nonce was read above the rewound reference: %v\n%s", err, f.sweepReport(t))
	}
	if sent := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'broadcast' AND attempt_count = 1`,
		f.asset.BlockchainID); sent != 1 || len(f.world.Sent()) != 1 {
		t.Fatalf("%d legs sent on their one claim and %d sends, want 1 and 1:\n%s", sent, len(f.world.Sent()),
			f.sweepReport(t))
	}
}

// A rewind inside the count lands after a leg is signed and before its first send: the send is refused unsent, and the
// reconciliation lane must not send those bytes either while the leg's evidence sits above the reference. Each refusal
// is back-pressure and spends nothing; once the scanner passes its old tip, every leg goes out once and settles.
func TestALegSignedBeforeARewindIsNotSentWhileItsEvidenceSitsAboveTheReference(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, 100*time.Millisecond, "FOR NO KEY UPDATE")
	config := evmsweep.SweepTaskConfig{
		Owner: "rewound-signing", LeaseDuration: 8 * time.Second, PlanningPageSize: 100, PollInterval: 20 * time.Millisecond,
	}.WorkerConfig()
	f.sweeps = newSweepWorkerWithConfig(t, f.db, f.asset, f.world, &drainResolver{t: t, db: f.db}, config)
	ctx := context.Background()
	f.planAll(t)
	for range 4 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	tip := f.tip(t)
	// Inside the signing transaction, so the rewind commits with the signed bytes.
	testutil.MustExec(t, f.db, fmt.Sprintf(`
		CREATE FUNCTION public.rewind_after_signing() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
		SET search_path = public AS $$
		BEGIN
			UPDATE chain_blocks SET status = 'orphaned', updated_at = clock_timestamp()
			 WHERE blockchain_id = '%[1]s' AND position > %[2]d AND status = 'canonical';
			UPDATE chain_sync_checkpoints AS checkpoint
			   SET next_position = block.position + 1, last_block_id = block.id, last_block_hash = block.block_hash,
			       version = checkpoint.version + 1, scanner_lag = 3, updated_at = clock_timestamp()
			  FROM chain_blocks AS block
			 WHERE checkpoint.id = '%[3]s' AND block.blockchain_id = checkpoint.blockchain_id
			   AND block.position = %[2]d AND block.status = 'canonical';
			RETURN NEW;
		END $$`, f.asset.BlockchainID, tip-3, f.checkpointID))
	testutil.MustExec(t, f.db, `CREATE TRIGGER rewind_after_signing AFTER INSERT ON evm_sweep_broadcast_attempts
		FOR EACH ROW WHEN (NEW.reconciliation_case_id IS NULL) EXECUTE FUNCTION public.rewind_after_signing()`)
	err := f.sweeps.ProcessNext(ctx)
	testutil.MustExec(t, f.db, `DROP TRIGGER rewind_after_signing ON evm_sweep_broadcast_attempts`)
	if !errors.Is(err, evmsweep.ErrInitialBroadcastRejected) || len(f.world.Sent()) != 0 || f.tip(t) != tip-3 {
		t.Fatalf("premise: the first send was not refused unsent by the rewind (%v, %d sent, tip %d):\n%s",
			err, len(f.world.Sent()), f.tip(t), f.sweepReport(t))
	}

	for range 8 {
		for _, task := range []func(context.Context) error{f.sweeps.ReconcileNext, f.sweeps.RecoverExpired,
			f.sweeps.SettleNext, f.sweeps.ProcessNext} {
			if err := task(ctx); err != nil {
				t.Fatalf("a lane under the rewind: %v", err)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	if sent := len(f.world.Sent()); sent != 0 {
		t.Fatalf("%d legs were sent while their evidence sat above the reference:\n%s", sent, f.sweepReport(t))
	}
	var refused struct {
		Rounds int64 `gorm:"column:rounds"`
		Spent  int64 `gorm:"column:spent"`
	}
	if err := f.db.Raw(`
		SELECT count(attempt.id) AS rounds, max(reconciliation.attempt_count) AS spent
		  FROM evm_sweep_reconciliation_cases AS reconciliation
		  LEFT JOIN evm_sweep_broadcast_attempts AS attempt
		    ON attempt.reconciliation_case_id = reconciliation.id
		   AND attempt.status = 'rejected' AND attempt.safe_error_code = 'reconciliation_pre_send_failed'
		 WHERE reconciliation.blockchain_id = ? AND reconciliation.status IN ('pending','retry')`,
		f.asset.BlockchainID).Scan(&refused).Error; err != nil {
		t.Fatal(err)
	}
	if refused.Rounds == 0 || refused.Spent != 0 {
		t.Fatalf("the reconciliation refused %d sends unsent and spent %d attempts, want at least one and none:\n%s",
			refused.Rounds, refused.Spent, f.sweepReport(t))
	}

	if err := f.tipAt(tip, 0); err != nil {
		t.Fatal(err)
	}
	f.scanner.start()
	tally := f.run(2*time.Minute, nil, func() bool { return f.sweepsSettled(t) })
	f.scanner.halt()
	report := f.sweepReport(t) + "\ntask errors:\n" + tally.String()
	if !f.sweepsSettled(t) {
		t.Fatalf("the sweeps did not settle once the scanner passed its old tip:\n%s", report)
	}
	if sent, calls, refusedSends := len(f.world.Sent()), f.world.SendCalls(), len(f.world.Refused()); sent != 3 ||
		calls != 3 || refusedSends != 0 {
		t.Fatalf("%d sends over %d calls and %d refused, want the three legs once each:\n%s", sent, calls,
			refusedSends, report)
	}
	if charged := f.scalar(t, drainChargedItems, f.asset.BlockchainID); charged != 0 {
		t.Fatalf("the rewind charged %d item attempts:\n%s", charged, report)
	}
}

// A rewind inside the count after a leg's claim lifts its evidence above the reference: the leg waits under its own
// lease, as for any back-pressure, and signs on that one claim once the scanner passes its old reference again.
func TestAClaimedLegWaitsOutAShallowRewindUnderItsOwnLease(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	ctx := context.Background()
	f.planAll(t)
	for range 4 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatal(err)
		}
	}

	tip := f.tip(t)
	rewound := make(chan error, 1)
	f.world.OnNext(drainBalanceRead, func() { rewound <- f.tipAt(tip-3, 3) })
	done := make(chan error, 1)
	go func() { done <- f.sweeps.ProcessNext(ctx) }()
	select {
	case err := <-rewound:
		if err != nil {
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("the leg was processed without reading its wallet: %v", err)
	case <-time.After(30 * time.Second):
		t.Fatal("no leg was claimed")
	}
	select {
	case err := <-done:
		t.Fatalf("the claimed leg gave up (%v) instead of waiting under its lease", err)
	case <-time.After(time.Second):
	}
	if claimed := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'signing' AND attempt_count = 1`,
		f.asset.BlockchainID); claimed != 1 {
		t.Fatalf("%d legs hold their first claim while they wait, want 1", claimed)
	}

	if err := f.tipAt(tip, 0); err != nil {
		t.Fatal(err)
	}
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("the leg once the scanner passed its old tip: %v", err)
		}
	case <-time.After(30 * time.Second):
		t.Fatal("the waiting leg never resumed")
	}
	if sent := f.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions WHERE blockchain_id = ? AND status = 'broadcast' AND attempt_count = 1`,
		f.asset.BlockchainID); sent != 1 || len(f.world.Sent()) != 1 {
		t.Fatalf("%d legs sent on their one claim and %d sends, want 1 and 1", sent, len(f.world.Sent()))
	}
}
