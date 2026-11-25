package repositories_test

import (
	"context"
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"
	"fiatless/internal/treasurycustody"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// The interleavings TLA+ found in the treasury hold's timing (SweepHold.tla), each beside its control, driven
// through SweepWorker.ReserveNext as fiatless_runtime over the drain world.

const usdcBlacklisted = "ethereum-mainnet-usdc-call-from-blacklisted.json"

// The sweep lane on a pool logged in as fiatless_runtime.
func (f *drainFixture) holdRaceLane(t *testing.T, poll time.Duration) *gorm.DB {
	t.Helper()
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, f.db, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if sqlDB, err := runtime.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	var role string
	if err := runtime.Raw(`SELECT current_user`).Scan(&role).Error; err != nil || role != testutil.PostgresRuntimeRole {
		t.Fatalf("the lane's pool runs as %q (%v), want %s", role, err, testutil.PostgresRuntimeRole)
	}
	config := evmsweep.SweepTaskConfig{
		Owner: "drain-lane", LeaseDuration: 2 * time.Minute, PlanningPageSize: 100, PollInterval: poll,
	}.WorkerConfig()
	f.sweeps = newSweepWorkerWithConfig(t, runtime, f.asset, f.world, &drainResolver{t: t, db: f.db}, config)
	return runtime
}

// The native wallet reserved while the token is held, so the token wallet's item is the only candidate left; keepRow
// leaves the hold's row standing after the issuer lifts that freeze.
func (f *drainFixture) holdRaceSetup(t *testing.T, keepRow bool) {
	t.Helper()
	ctx := context.Background()
	f.world.refuseTransfers(refusedSender(sweepTreasuryAddress, testutil.RecordedEthCallError(t, usdtFrozenTreasury)))
	queued := func(token bool, wallet uuid.UUID) int64 {
		return f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE blockchain_id = ? AND status = 'queued'
			AND (chain_asset_id = ?) = ? AND deposit_wallet_id <> ?`,
			f.asset.BlockchainID, f.asset.TokenAssetID, token, wallet)
	}
	for pass := 0; pass < 20 && queued(false, uuid.Nil) > 0; pass++ {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatalf("setup pass %d: %v", pass, err)
		}
	}
	if queued(false, uuid.Nil) != 0 || f.itemStatus(t, f.nativeWallet.ID, f.asset.NativeAssetID) != "reserved" ||
		!f.held(t) || f.itemStatus(t, f.tokenWallet.ID, f.asset.TokenAssetID) != "queued" {
		t.Fatalf("setup: want the native item reserved and the token held and queued:\n%s", f.sweepReport(t))
	}
	f.world.refuseTransfers(nil)
	if keepRow {
		return
	}
	if err := treasurycustody.RecordTransferRefusal(ctx, f.db, f.asset.BlockchainID, f.asset.TokenAssetID,
		false); err != nil {
		t.Fatal(err)
	}
	// The native wallet's zero-balance token item goes too; the token wallet's own item, when chosen, meets a fence.
	tokenRead := "token " + drainBalanceRead + " of " + strings.ToLower(*f.tokenWallet.Address)
	for pass := 0; pass < 30 && queued(true, f.tokenWallet.ID) > 0; pass++ {
		f.world.OnNext(tokenRead, func() { _ = f.db.Exec(drainFenceSQL, f.checkpointID).Error })
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatalf("setup pass %d: %v", pass, err)
		}
		f.world.OnNext(tokenRead, nil)
		f.heal(t)
	}
	item := f.tokenItem(t, f.tokenWallet.ID)
	if queued(true, f.tokenWallet.ID) != 0 || queued(false, uuid.Nil) != 0 || item.Status != "queued" ||
		item.Attempts != 0 || item.Tried || len(f.observedAt(t)) != 0 || f.held(t) {
		t.Fatalf("setup: want only the token wallet's item queued, untried and unobserved, with no hold; item %+v:\n%s",
			item, f.sweepReport(t))
	}
}

// lockNativeObservationReference's block in count mode.
func (f *drainFixture) reference(t *testing.T) int64 {
	t.Helper()
	return f.scalar(t, `SELECT next_position - ? FROM chain_sync_checkpoints WHERE id = ?`, drainRequired, f.checkpointID)
}

// The issuer refuses the treasury from block `from` on, and with recipientToo transfers to it as well (USDC's
// blacklist, a pause); during runs first inside every simulated call.
func (f *drainFixture) freezeFrom(
	from int64, recipientToo bool, refusal error, during func(call ethereum.CallMsg, at int64),
) func(ethereum.CallMsg) error {
	treasury := common.HexToAddress(sweepTreasuryAddress)
	return func(call ethereum.CallMsg) error {
		calls := f.world.Simulated()
		at, err := f.world.positionOf(calls[len(calls)-1].hash)
		if err != nil {
			return err
		}
		if during != nil {
			during(call, at)
		}
		if at < from {
			return nil
		}
		if call.From == treasury || recipientToo && transfersTo(call, treasury) {
			return refusal
		}
		return nil
	}
}

func transfersTo(call ethereum.CallMsg, to common.Address) bool {
	return len(call.Data) == 68 && common.BytesToAddress(call.Data[16:36]) == to
}

// The blocks of the token wallet's ERC-20 observations, oldest first.
func (f *drainFixture) observedAt(t *testing.T) []int64 {
	t.Helper()
	var positions []int64
	if err := f.db.Raw(`
		SELECT observation.block_position FROM evm_sweep_erc20_balance_observations AS observation
		  JOIN evm_sweep_items AS item ON item.id = observation.evm_sweep_item_id
		 WHERE item.deposit_wallet_id = ? ORDER BY observation.observed_at, observation.id`,
		f.tokenWallet.ID).Scan(&positions).Error; err != nil {
		t.Fatal(err)
	}
	return positions
}

// The blocks the treasury's transfer of nothing to itself was asked at.
func (f *drainFixture) probeBlocks() []int64 {
	var blocks []int64
	for _, probe := range f.treasuryProbes() {
		at, err := f.world.positionOf(probe.hash)
		if err != nil {
			at = -1
		}
		blocks = append(blocks, at)
	}
	return blocks
}

// The token's transfers into the treasury the node took.
func (f *drainFixture) tokenSendsToTreasury() []*big.Int {
	var amounts []*big.Int
	for _, sent := range f.world.Sent() {
		if sent.To() != nil && *sent.To() == common.HexToAddress(drainTokenContract) &&
			transfersTo(ethereum.CallMsg{Data: sent.Data()}, common.HexToAddress(sweepTreasuryAddress)) {
			amounts = append(amounts, new(big.Int).SetBytes(sent.Data()[36:68]))
		}
	}
	return amounts
}

// Held, queued, uncharged and never planned, then still so after the lanes ran with the scanner.
func (f *drainFixture) requireTokenWaits(t *testing.T, lanes time.Duration) {
	t.Helper()
	check := func(when string) {
		item := f.tokenItem(t, f.tokenWallet.ID)
		if !f.held(t) || item.Status != "queued" || item.Attempts != 0 || item.Tried {
			t.Fatalf("%s the token is held=%t with item %+v, want held, queued and never charged:\n%s",
				when, f.held(t), item, f.sweepReport(t))
		}
		if err := f.walletUntouched(t, f.tokenWallet.ID); err != nil {
			t.Fatalf("%s %v:\n%s", when, err, f.sweepReport(t))
		}
	}
	check("after the pass")
	if lanes == 0 {
		return
	}
	f.scanner.start()
	tally := f.run(lanes, nil, func() bool { return false })
	f.scanner.halt()
	check("after the lanes ran")
	if sends := f.tokenSendsToTreasury(); len(sends) != 0 {
		t.Fatalf("the token moved %v into the treasury it refuses; tally:\n%s", sends, tally)
	}
}

// The scanner commits a block inside the hold pass's probe, so the plan observes the next block, where the issuer's
// freeze already stands; USDT checks only the sender, so the plan's simulation passes. The probe at the plan's own
// block holds the token: nothing is reserved on that block and nothing reaches the frozen treasury.
func TestATokenIsNotReservedOnAPlanBlockWhereItsTreasuryIsFrozen(t *testing.T) {
	t.Parallel()
	for _, race := range []bool{false, true} {
		t.Run(map[bool]string{false: "control", true: "race"}[race], func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			f.planAll(t)
			f.holdRaceLane(t, 20*time.Millisecond)
			f.holdRaceSetup(t, false)
			freeze := f.reference(t) + 1
			treasury := common.HexToAddress(sweepTreasuryAddress)
			stepped := false
			f.world.refuseTransfers(f.freezeFrom(freeze, false, testutil.RecordedEthCallError(t, usdtFrozenTreasury),
				func(call ethereum.CallMsg, _ int64) {
					if race && !stepped && call.From == treasury {
						stepped = true
						f.scanner.step(time.Millisecond, 0)
					}
				}))
			if !race {
				f.scanner.step(time.Millisecond, 0)
			}
			before := len(f.probeBlocks())
			passErr := f.sweeps.ReserveNext(context.Background())
			asked, observed := f.probeBlocks()[before:], f.observedAt(t)
			t.Logf("freeze from block %d; this pass asked at %v; observed at %v", freeze, asked, observed)
			if race && (len(asked) == 0 || asked[0] >= freeze || len(observed) == 0 || observed[0] < freeze) {
				t.Fatalf("the race's hold probe asked at %v and its plan observed at %v: want below and at or above "+
					"block %d, or this proves nothing", asked, observed, freeze)
			}
			f.requireTokenWaits(t, 3*time.Second)
			if passErr != nil {
				t.Fatalf("the pass: %v", passErr)
			}
		})
	}
}

// The same split with USDC's blacklist, which refuses transfers to the treasury too: the plan's simulation would
// revert and charge the wallet for the treasury's freeze. The probe at the plan's block holds it, uncharged.
func TestAUSDCWalletIsNotChargedForAFreezeOnlyItsPlanBlockShows(t *testing.T) {
	t.Parallel()
	for _, race := range []bool{false, true} {
		t.Run(map[bool]string{false: "control", true: "race"}[race], func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			f.planAll(t)
			f.holdRaceLane(t, 20*time.Millisecond)
			f.holdRaceSetup(t, false)
			freeze := f.reference(t) + 1
			treasury := common.HexToAddress(sweepTreasuryAddress)
			stepped := false
			f.world.refuseTransfers(f.freezeFrom(freeze, true, testutil.RecordedEthCallError(t, usdcBlacklisted),
				func(call ethereum.CallMsg, _ int64) {
					if race && !stepped && call.From == treasury {
						stepped = true
						f.scanner.step(time.Millisecond, 0)
					}
				}))
			if !race {
				f.scanner.step(time.Millisecond, 0)
			}
			before := len(f.probeBlocks())
			passErr := f.sweeps.ReserveNext(context.Background())
			asked, observed := f.probeBlocks()[before:], f.observedAt(t)
			if race && (len(asked) == 0 || asked[0] >= freeze || len(observed) == 0 || observed[0] < freeze) {
				t.Fatalf("the race's hold probe asked at %v and its plan observed at %v: want below and at or above "+
					"block %d, or this proves nothing", asked, observed, freeze)
			}
			f.requireTokenWaits(t, 0)
			if passErr != nil {
				t.Fatalf("the pass: %v", passErr)
			}
		})
	}
}

// ReserveNext waits out back-pressure inside its tick and retries its candidate; the payout lane records the
// treasury's refusal it saw at the head during the wait. The retry's reservation reads that row and leaves the
// wallet queued, uncharged.
func TestABackPressureRetryDoesNotReserveATokenHeldDuringTheWait(t *testing.T) {
	for _, race := range []bool{false, true} {
		t.Run(map[bool]string{false: "control", true: "race"}[race], func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			f.planAll(t)
			f.holdRaceLane(t, 20*time.Millisecond)
			f.holdRaceSetup(t, false)
			// The production poll, so the in-tick wait is 5 s.
			f.holdRaceLane(t, 30*time.Second)
			ctx := context.Background()
			f.world.refuseTransfers(f.freezeFrom(f.world.Head()+1, false,
				testutil.RecordedEthCallError(t, usdtFrozenTreasury), nil))
			record := func() error {
				_, _, err := treasurycustody.TokenRefusal(ctx, f.db, f.asset.BlockchainID, f.asset.TokenAssetID, true)
				return err
			}
			waited := make(chan error, 1)
			if race {
				f.world.OnNext(drainBalanceRead, func() {
					if err := f.db.Exec(`UPDATE chain_sync_checkpoints SET scanner_lag = ?,
						observed_position = next_position - 1 + ? WHERE id = ?`,
						drainRequired, drainRequired, f.checkpointID).Error; err != nil {
						waited <- err
						return
					}
					go func() {
						time.Sleep(100 * time.Millisecond)
						waited <- errors.Join(record(), f.db.Exec(`UPDATE chain_sync_checkpoints SET scanner_lag = 0,
							observed_position = next_position - 1 WHERE id = ?`, f.checkpointID).Error)
					}()
				})
			} else if err := record(); err != nil {
				t.Fatal(err)
			}
			logs := captureSweepLaneLog(t)
			passErr := f.sweeps.ReserveNext(ctx)
			if race {
				if err := <-waited; err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(logs.String(), "an EVM sweep waits for the scanner inside its tick") ||
					len(f.observedAt(t)) == 0 {
					t.Fatalf("the pass never waited and observed again, so this proves nothing:\n%s", logs.String())
				}
			}
			f.requireTokenWaits(t, 3*time.Second)
			if passErr != nil {
				t.Fatalf("the pass: %v", passErr)
			}
		})
	}
}

// An earlier freeze's row stands; the payout lane records a re-freeze it saw at the head while the hold pass's probe
// asks at an older, accepting block. The pass lifts only the row it read, so the fresher refusal stands: payable reads
// 0 beside it and the wallet waits.
func TestTheHoldsLiftKeepsARefusalRecordedDuringItsProbe(t *testing.T) {
	// The control (refusal recorded before the pass) is TestARefreezeSeenAtTheHeadIsNotLiftedByABlockOlderThanIt.
	for _, race := range []bool{true} {
		t.Run(map[bool]string{false: "control", true: "race"}[race], func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			f.planAll(t)
			f.holdRaceLane(t, 20*time.Millisecond)
			payouts := f.payoutWorker(t)
			f.readTreasury(t)
			f.holdRaceSetup(t, true)
			ctx := context.Background()
			first := f.refusedAt(t)
			// Blocks made after the first row reach the reference, so a passing probe could lift it.
			time.Sleep(time.Until(first.Truncate(time.Second).Add(time.Second)))
			for range drainRequired + 1 {
				f.scanner.step(time.Millisecond, 0)
			}
			if _, _, failures := f.scanner.counts(); len(failures) > 0 {
				t.Fatalf("the scanner failed: %v", failures)
			}
			time.Sleep(1100 * time.Millisecond)
			treasury := common.HexToAddress(sweepTreasuryAddress)
			recorded := false
			var recordErr error
			refreeze := func() {
				_, _, recordErr = treasurycustody.TokenRefusal(ctx, f.db, f.asset.BlockchainID, f.asset.TokenAssetID, true)
				recorded = true
			}
			f.world.refuseTransfers(f.freezeFrom(f.world.Head()+1, false,
				testutil.RecordedEthCallError(t, usdtFrozenTreasury), func(call ethereum.CallMsg, _ int64) {
					if race && !recorded && call.From == treasury {
						refreeze()
					}
				}))
			if !race {
				refreeze()
			}
			logs := captureSweepLaneLog(t)
			passErr := f.sweeps.ReserveNext(ctx)
			if recordErr != nil || !recorded {
				t.Fatalf("the payout lane's record: recorded %t, %v", recorded, recordErr)
			}
			if !f.held(t) {
				t.Fatalf("the pass erased the refusal the payout lane recorded during its probe:\n%s", f.sweepReport(t))
			}
			refused := f.refusedAt(t)
			if !refused.After(first) {
				t.Fatalf("refused_at %s did not move past the first row's %s", refused, first)
			}
			if strings.Contains(logs.String(), "the token accepts the treasury's own transfer again") {
				t.Fatalf("the pass logged a lift of a refusal recorded after it read the row:\n%s", logs.String())
			}
			if got := f.tokenOverview(t, payouts); got.Payable != "0" || got.TransferRefusal == nil ||
				!got.TransferRefusal.Since.Equal(refused) {
				t.Fatalf("the re-frozen token reads %s beside %+v, want 0 beside the refusal since %s",
					got.Payable, got.TransferRefusal, refused)
			}
			f.requireTokenWaits(t, 3*time.Second)
			if passErr != nil {
				t.Fatalf("the pass: %v", passErr)
			}
		})
	}
}

// The issuer unfreezes at the head while the reference still shows the freeze; the payout lane's passing estimate
// lifts the row between the hold pass and the candidate query. The plan's block still refuses, so the USDC wallet
// is held, not charged.
func TestAPayoutLiftBeforeTheCandidateDoesNotChargeAUSDCWallet(t *testing.T) {
	t.Parallel()
	for _, race := range []bool{false, true} {
		t.Run(map[bool]string{false: "control", true: "race"}[race], func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			f.planAll(t)
			laneDB := f.holdRaceLane(t, 20*time.Millisecond)
			f.holdRaceSetup(t, true)
			ctx := context.Background()
			unfreeze := f.world.Head() + 1
			blacklisted := testutil.RecordedEthCallError(t, usdcBlacklisted)
			treasury := common.HexToAddress(sweepTreasuryAddress)
			f.world.refuseTransfers(func(call ethereum.CallMsg) error {
				calls := f.world.Simulated()
				at, err := f.world.positionOf(calls[len(calls)-1].hash)
				if err != nil {
					return err
				}
				if at < unfreeze && (call.From == treasury || transfersTo(call, treasury)) {
					return blacklisted
				}
				return nil
			})
			lifts := 0
			if race {
				// Right before nextReservableSweepItem's query.
				if err := laneDB.Callback().Row().Before("gorm:row").Register("hold-race:payout-lift",
					func(db *gorm.DB) {
						if sql := db.Statement.SQL.String(); strings.Contains(sql, "random()") &&
							strings.Contains(sql, "treasury_transfer_refusals") {
							if err := treasurycustody.RecordTransferRefusal(ctx, f.db, f.asset.BlockchainID,
								f.asset.TokenAssetID, false); err == nil {
								lifts++
							}
						}
					}); err != nil {
					t.Fatal(err)
				}
			}
			var passErrs []error
			for pass := 0; pass < 10; pass++ {
				if err := f.sweeps.ReserveNext(ctx); err != nil {
					passErrs = append(passErrs, err)
				}
			}
			if race && (lifts == 0 || len(f.observedAt(t)) == 0) {
				t.Fatalf("%d lifts and observations at %v, so this proves nothing", lifts, f.observedAt(t))
			}
			f.requireTokenWaits(t, 0)
			if len(passErrs) > 0 {
				t.Fatalf("the passes failed: %v", passErrs)
			}
		})
	}
}
