package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// Treasury nonces mined at position that the gateway never allocated, as a wallet holding the treasury key sends them.
func (w *drainWorld) minedFromTreasury(t *testing.T, position int64, count uint64) {
	t.Helper()
	treasury := common.HexToAddress(sweepTreasuryAddress)
	w.mu.Lock()
	defer w.mu.Unlock()
	for nonce := range count {
		signed, err := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce: nonce, GasPrice: big.NewInt(drainGasPrice), Gas: drainNativeGas, To: &treasury, Value: new(big.Int),
		}), types.LatestSignerForChainID(big.NewInt(drainChainID)), sweepFixtureTreasurySigner(t).GetPrivateKey())
		if err != nil {
			t.Fatal(err)
		}
		w.sent = append(w.sent, signed)
		w.landed[signed.Hash()] = position
	}
}

// What the treasury's nonce gate shows for a top-up: its signed nonce, or "-", and the drift rows.
func (f *drainFixture) topUpNonce(t *testing.T) (string, []string) {
	t.Helper()
	var signed []string
	if err := f.db.Raw(`
		SELECT intent.protocol_identity->>'nonce' FROM evm_sweep_signed_transaction_intents AS intent
		  JOIN evm_sweep_leg_executions AS execution ON execution.id = intent.evm_sweep_leg_execution_id
		 WHERE execution.blockchain_id = ? AND execution.kind = 'gas_top_up'`,
		f.asset.BlockchainID).Scan(&signed).Error; err != nil {
		t.Fatal(err)
	}
	var drifts []string
	if err := f.db.Raw(`
		SELECT pending_nonce::text || ' over ' || next_nonce::text FROM evm_treasury_nonce_drifts
		 WHERE blockchain_id = ? AND address = ?`, f.asset.BlockchainID, sweepTreasuryAddress).
		Scan(&drifts).Error; err != nil {
		t.Fatal(err)
	}
	if len(signed) == 0 {
		return "-", drifts
	}
	return strings.Join(signed, ","), drifts
}

// NONCE3's rule on the sweep lane. A gas top-up signs as the treasury at the cursor it shares with payouts (or, before
// the network's first, at the pending count), so one read at the confirmed block tells whether an outside
// transaction took that nonce behind a stale count. Taken, the top-up is held under the drift and named; free, it signs
// as before. A native leg, signed by its deposit wallet, reads nothing.
func TestATopUpWaitsWhileTheConfirmedBlockShowsTheTreasurysNextNonceTaken(t *testing.T) {
	cursor := func(next uint64) *uint64 { return &next }
	for name, tc := range map[string]struct {
		// The gateway's next nonce, nil before its first; the node's pending count; nonces mined by the confirmed block.
		cursor         *uint64
		pending, mined uint64
		held           bool
		next           uint64
	}{
		"no cursor yet, a stale count":                   {pending: 0, mined: 1, held: true, next: 0},
		"the count at the cursor":                        {cursor: cursor(1), pending: 1, mined: 2, held: true, next: 1},
		"the count below it, two outside nonces":         {cursor: cursor(3), pending: 2, mined: 5, held: true, next: 3},
		"the confirmed block at the cursor":              {cursor: cursor(2), pending: 2, mined: 2, next: 2},
		"a lagging count below the gateway's own nonces": {cursor: cursor(5), pending: 3, mined: 4, next: 5},
		"no cursor yet, the count fresh":                 {pending: 1, mined: 1, next: 1},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			if tc.cursor != nil {
				testutil.MustExec(t, f.db, `
					INSERT INTO evm_account_nonce_states (
						id, blockchain_id, address, next_nonce, observed_pending_nonce, observed_at, version, metadata)
					VALUES (?, ?, ?, ?::numeric, ?::numeric, clock_timestamp(), 0, '{}'::jsonb)`,
					uuid.New(), f.asset.BlockchainID, sweepTreasuryAddress,
					strconv.FormatUint(*tc.cursor, 10), strconv.FormatUint(*tc.cursor, 10))
			}
			f.world.minedFromTreasury(t, 1, tc.mined)
			f.world.mu.Lock()
			f.world.nonces[common.HexToAddress(sweepTreasuryAddress)] = tc.pending
			f.world.mu.Unlock()
			f.planAll(t)
			ctx := context.Background()
			for range 4 {
				if err := f.sweeps.ReserveNext(ctx); err != nil {
					t.Fatal(err)
				}
			}
			logs := captureSweepLaneLog(t)
			// As the lane connects: the drift row is written with the runtime's grants.
			var held []error
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				config := evmsweep.SweepTaskConfig{
					Owner: "drain-lane", LeaseDuration: 2 * time.Minute, PlanningPageSize: 100,
					PollInterval: 20 * time.Millisecond,
				}.WorkerConfig()
				lane := newSweepWorkerWithConfig(t, runtime, f.asset, f.world, &drainResolver{t: t, db: f.db}, config)
				// The native leg and the top-up, in either order, then nothing claimable.
				for range 3 {
					if err := lane.ProcessNext(ctx); errors.Is(err, evmsweep.ErrExecutionNonceDrift) {
						held = append(held, err)
					}
				}
			})

			signed, drifts := f.topUpNonce(t)
			native := f.scalar(t, `
				SELECT count(*) FROM evm_sweep_signed_transaction_intents AS intent
				  JOIN evm_sweep_leg_executions AS execution ON execution.id = intent.evm_sweep_leg_execution_id
				 WHERE execution.blockchain_id = ? AND execution.kind = 'native_transfer'`, f.asset.BlockchainID)
			reference := f.world.Header(drainChainLength + 1 - drainRequired).Hash()
			reads := f.world.NonceReads()
			if native != 1 || len(reads) != 1 || reads[0].BlockHash == nil || *reads[0].BlockHash != reference ||
				!reads[0].RequireCanonical {
				t.Fatalf("the top-up signed at %s and %d native legs after the nonce was read at %+v, want the native "+
					"leg signed and one read, the top-up's, at the confirmed block %s", signed, native, reads, reference)
			}
			if !tc.held {
				if signed != fmt.Sprint(tc.next) || len(drifts) != 0 || len(held) != 0 {
					t.Fatalf("the top-up signed at %s with drifts %v and holds %v, want it signed at %d as before",
						signed, drifts, held, tc.next)
				}
				return
			}
			treasurySends := uint64(0)
			for _, sent := range f.world.Sent() {
				sender, _ := types.Sender(types.LatestSignerForChainID(big.NewInt(drainChainID)), sent)
				if sender == common.HexToAddress(sweepTreasuryAddress) {
					treasurySends++
				}
			}
			if signed != "-" || len(held) != 1 || treasurySends != tc.mined || len(f.world.Refused()) != 0 {
				t.Fatalf("the top-up signed at %s with holds %v, the treasury sent %d beside the %d outside nonces "+
					"and %v were refused; want it held unsigned", signed, held, treasurySends-tc.mined, tc.mined,
					f.world.Refused())
			}
			if want := fmt.Sprintf("%d over %d", tc.mined, tc.next); len(drifts) != 1 || drifts[0] != want {
				t.Fatalf("the drift is %v, want the confirmed block's %s", drifts, want)
			}
			want := fmt.Sprintf("blockchain_id=%s pending_nonce=%d account_nonce=%d next_nonce=%d block_position=%d",
				f.asset.BlockchainID, tc.pending, tc.mined, tc.next, drainChainLength+1-drainRequired)
			if logged := logs.String(); !strings.Contains(logged, want) || !strings.Contains(logged,
				"a stale EVM treasury pending nonce, one the chain has already taken, holds its sweep gas top-ups back") {
				t.Fatalf("logged %s; want the hold named with %s", logged, want)
			}
		})
	}
}
