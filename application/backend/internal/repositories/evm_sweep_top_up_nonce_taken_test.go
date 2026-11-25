package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/evmsweep"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/core/types"
	gethrpc "github.com/ethereum/go-ethereum/rpc"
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

// NONCE3's rule on the sweep lane. A gas top-up signs as the treasury at the cursor it shares with payouts (0 before
// the network's first), so one read at the confirmed block tells whether an outside transaction took that nonce behind
// a stale count. Taken, the top-up is held under the drift and named; free, it signs as before. The native leg reads
// its own deposit address there, for its first nonce.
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
		"no cursor yet, nothing outside":                 {pending: 0, mined: 0, next: 0},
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
				// The native leg and the top-up, in either order, then nothing claimable; a hold fails no cycle.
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
			if native != 1 || len(reads) != 2 || slices.ContainsFunc(reads, func(read gethrpc.BlockNumberOrHash) bool {
				return read.BlockHash == nil || *read.BlockHash != reference || !read.RequireCanonical
			}) {
				t.Fatalf("the top-up signed at %s and %d native legs after the nonce was read at %+v, want the native "+
					"leg signed and one read for each leg at the confirmed block %s", signed, native, reads, reference)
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
			if signed != "-" || len(held) != 0 || treasurySends != tc.mined || len(f.world.Refused()) != 0 {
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

// The treasury's nonces 0-2 mined at block 1 outside the gateway, whose cursor stands at 2: the gateway's own two sends
// and one an operator made by hand. The node's pending count is fresh, at 3, and no payout is queued.
func (f *drainFixture) outsideNonceAboveTheCursor(t *testing.T) {
	t.Helper()
	f.world.minedFromTreasury(t, 1, 3)
	f.world.mu.Lock()
	f.world.nonces[common.HexToAddress(sweepTreasuryAddress)] = 3
	f.world.mu.Unlock()
	testutil.MustExec(t, f.db, `
		INSERT INTO evm_account_nonce_states (
			id, blockchain_id, address, next_nonce, observed_pending_nonce, observed_at, version, metadata)
		VALUES (?, ?, ?, 2, 2, clock_timestamp(), 0, '{}'::jsonb)`,
		uuid.New(), f.asset.BlockchainID, sweepTreasuryAddress)
}

// The production lane with the runtime's grants, following depth.
func (f *drainFixture) runtimeLane(
	t *testing.T, runtime *gorm.DB, node sweepFixtureNode, lease time.Duration, depth uint64,
) *evmsweep.SweepWorker {
	t.Helper()
	config := evmsweep.SweepTaskConfig{
		Owner: "drain-lane", LeaseDuration: lease, PlanningPageSize: 100, PollInterval: 20 * time.Millisecond,
	}.WorkerConfig()
	config.ReorgDepth = depth
	return newSweepWorkerWithConfig(t, runtime, f.asset, node, &drainResolver{t: t, db: f.db}, config)
}

// The answers kept as proof that the treasury's nonce 2 is spent, as position/account nonce/depth.
func (f *drainFixture) outsideNonceProofs(t *testing.T) []string {
	t.Helper()
	var proofs []string
	if err := f.db.Raw(`
		SELECT block_position || '/' || account_nonce || '/' || followed_reorg_depth FROM evm_nonce_consumption_proofs
		 WHERE blockchain_id = ? AND address = ? AND nonce = 2 ORDER BY block_position`,
		f.asset.BlockchainID, sweepTreasuryAddress).Scan(&proofs).Error; err != nil {
		t.Fatal(err)
	}
	return proofs
}

// Every treasury send but the three outside ones, by nonce, and every send the node refused.
func (f *drainFixture) gatewayTreasurySends() ([]uint64, []error) {
	var nonces []uint64
	for _, sent := range f.world.Sent() {
		sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(drainChainID)), sent)
		if err == nil && sender == common.HexToAddress(sweepTreasuryAddress) && sent.Nonce() >= 3 {
			nonces = append(nonces, sent.Nonce())
		}
	}
	return nonces, f.world.Refused()
}

// The drain world with the treasury's block-hash nonce reads hooked: onRead runs once at the next one (a top-up's check
// at its reference), and answer, when set, is what the node says there; refuse refuses them all.
type drainHookedNonceReads struct {
	*drainWorld
	onRead func()
	answer *uint64
	refuse bool
}

func (n *drainHookedNonceReads) CallContext(ctx context.Context, result any, method string, args ...any) error {
	if len(args) == 0 || args[0] != common.HexToAddress(sweepTreasuryAddress) {
		return n.drainWorld.CallContext(ctx, result, method, args...)
	}
	if hook := n.onRead; hook != nil {
		n.onRead = nil
		hook()
	}
	if n.refuse {
		return errors.New("missing trie node")
	}
	if n.answer != nil {
		nonce := hexutil.Uint64(*n.answer)
		*(result.(**hexutil.Uint64)) = &nonce
		return nil
	}
	return n.drainWorld.CallContext(ctx, result, method, args...)
}

// Plans and reserves both wallets, then runs the lane's claims: the native leg and the top-up, then nothing claimable.
// Every error a claim returned: a clean hold returns none, since it fails no cycle.
func (f *drainFixture) claimTopUpOnce(t *testing.T, node sweepFixtureNode, depth uint64) []error {
	t.Helper()
	f.planAll(t)
	ctx := context.Background()
	for range 4 {
		if err := f.sweeps.ReserveNext(ctx); err != nil {
			t.Fatal(err)
		}
	}
	var held []error
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		lane := f.runtimeLane(t, runtime, node, 2*time.Minute, depth)
		for range 3 {
			if err := lane.ProcessNext(ctx); err != nil {
				held = append(held, err)
			}
		}
	})
	return held
}

// No claim failed its cycle; the hold itself shows in the drift row and the log.
func heldCleanly(held []error) bool {
	return len(held) == 0
}

const outsideNonceHold = "an EVM treasury pending nonce the gateway did not allocate holds its sweep gas top-ups back"

// S2 (integ2's A2): an outside treasury send that mined leaves the pending count above the cursor, and no payout is
// queued to adopt it. Each top-up claim waits named (the drift row, a WARN with the next step) and the first keeps its
// answer at its reference as the proof, once however many claims miss; once that answer has sunk below the followed
// reorg depth a claim adopts the nonce as a payout would, signs above it, and the token sweeps. The drift row goes.
func TestATopUpAdoptsAnOutsideTreasuryNonceOnceItsProofSinks(t *testing.T) {
	f := newDrainFixture(t, 300*time.Millisecond, "FOR NO KEY UPDATE")
	f.outsideNonceAboveTheCursor(t)
	logs := captureSweepLaneLog(t)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		// Deep enough that the kept answer outlives a claim's lease before it sinks.
		f.sweeps = f.runtimeLane(t, runtime, f.world, 10*time.Second, 120)
		// The chain still: nothing can sink.
		f.run(2*time.Second, nil, func() bool { return false })
		reference := drainChainLength + 1 - drainRequired
		signed, drifts := f.topUpNonce(t)
		sends, refused := f.gatewayTreasurySends()
		proofs := f.outsideNonceProofs(t)
		if signed != "-" || len(sends) != 0 || len(refused) != 0 || len(drifts) != 1 || drifts[0] != "3 over 2" ||
			len(proofs) != 1 || proofs[0] != fmt.Sprintf("%d/3/120", reference) {
			t.Fatalf("held: top-up signed at %s, treasury sent %v, refused %v, drifts %v, proofs %v; want it unsigned, "+
				"the drift 3 over 2 and the reference's answer kept at %d", signed, sends, refused, drifts, proofs,
				reference)
		}
		want := fmt.Sprintf("blockchain_id=%s pending_nonce=3 next_nonce=2 account_nonce=3 block_position=%d",
			f.asset.BlockchainID, reference)
		if logged := logs.String(); !strings.Contains(logged, outsideNonceHold) || !strings.Contains(logged, want) ||
			!strings.Contains(logged, "the top-ups resume by themselves") {
			t.Fatalf("logged %s; want the hold named with %s and its next step", logged, want)
		}

		f.scanner.start()
		tally := f.run(150*time.Second, nil, func() bool { return f.sweepsSettled(t) })
		f.scanner.halt()
		signed, drifts = f.topUpNonce(t)
		sends, refused = f.gatewayTreasurySends()
		proofs = f.outsideNonceProofs(t)
		report := fmt.Sprintf("top-up signed at %s, treasury sent %v, refused %v, drifts %v, proofs %v\n%s\ntasks:\n%s",
			signed, sends, refused, drifts, proofs, f.sweepReport(t), tally)
		if !f.sweepsSettled(t) || signed != "3" || len(sends) != 1 || sends[0] != 3 || len(refused) != 0 {
			t.Fatalf("once the kept answer sank, want the top-up adopted and signed once at 3 and both sweeps "+
				"settled:\n%s", report)
		}
		if len(drifts) != 0 || len(proofs) != 1 || strings.Count(logs.String(), outsideNonceHold) < 2 {
			t.Fatalf("want the drift gone, one kept answer, and each held claim warned:\n%s", report)
		}
		// The adopted top-up's own nonce, landed, now bounds what a node may answer there.
		if err := evmoutbound.CheckOwnNonces(f.db, f.asset.BlockchainID, sweepTreasuryAddress, f.tip(t), 3); !errors.As(
			err, new(*evmoutbound.BelowOwnNoncesError)) {
			t.Fatalf("the landed top-up at 3 does not count as the gateway's own: %v", err)
		}
	})
}

// The answer the treasury's nonce 2 is spent, kept at block 1 by a reader following depth: sunk at once here.
func (f *drainFixture) keepOutsideNonceProof(t *testing.T, depth uint64) {
	t.Helper()
	var block struct {
		ID   uuid.UUID `gorm:"column:id"`
		Hash string    `gorm:"column:block_hash"`
	}
	if err := f.db.Raw(`SELECT id, block_hash FROM chain_blocks WHERE blockchain_id = ? AND position = 1`,
		f.asset.BlockchainID).Scan(&block).Error; err != nil {
		t.Fatal(err)
	}
	if err := evmoutbound.RecordNonceConsumption(f.db, evmoutbound.ConsumedNonceCheck{
		BlockchainID: f.asset.BlockchainID, Address: sweepTreasuryAddress, Nonce: "2", BlockID: block.ID,
		BlockPosition: 1, BlockHash: block.Hash, ReorgDepth: depth,
	}, 3, "drain-rpc", "an-earlier-reader"); err != nil {
		t.Fatal(err)
	}
}

// Without the followed reorg depth the lane adopts nothing itself, not even on an answer a payout kept that has sunk:
// the top-up waits named with a payout as the next step, and keeps no proof of its own.
func TestATopUpWithoutAReorgDepthWaitsNamedForAPayout(t *testing.T) {
	for name, kept := range map[string][]string{
		"nothing kept":                {},
		"a payout's sunk answer kept": {"1/3/4"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			f.outsideNonceAboveTheCursor(t)
			if len(kept) > 0 {
				f.keepOutsideNonceProof(t, 4)
			}
			logs := captureSweepLaneLog(t)
			held := f.claimTopUpOnce(t, f.world, 0)
			signed, drifts := f.topUpNonce(t)
			if proofs := f.outsideNonceProofs(t); signed != "-" || !heldCleanly(held) || len(drifts) != 1 ||
				drifts[0] != "3 over 2" || strings.Join(proofs, ",") != strings.Join(kept, ",") {
				t.Fatalf("top-up signed at %s with holds %v, drifts %v and proofs %v; want it held once, named "+
					"3 over 2, and no proof but %v", signed, held, drifts, proofs, kept)
			}
			if logged := logs.String(); !strings.Contains(logged, outsideNonceHold) ||
				!strings.Contains(logged, "queue a payout on this network") {
				t.Fatalf("logged %s; want the hold named with a payout as the next step", logged)
			}
		})
	}
}

// R5: an answer read above the top-up's reference block is not its evidence, sunk or not. The chain moves on between
// the claim's reads and its signing and a sunk answer there reaches the pending count: the claim still waits and keeps
// its own answer at its reference.
func TestATopUpAdoptsNoProofAboveItsReference(t *testing.T) {
	t.Parallel()
	f := newDrainFixture(t, time.Second, "FOR UPDATE")
	f.outsideNonceAboveTheCursor(t)
	reference := int64(drainChainLength + 1 - drainRequired)
	node := &drainHookedNonceReads{drainWorld: f.world, onRead: func() {
		f.scanner.step(time.Millisecond, 0)
		var block struct {
			ID   uuid.UUID `gorm:"column:id"`
			Hash string    `gorm:"column:block_hash"`
		}
		if err := f.db.Raw(`SELECT id, block_hash FROM chain_blocks WHERE blockchain_id = ? AND position = ?`,
			f.asset.BlockchainID, reference+1).Scan(&block).Error; err != nil {
			t.Fatal(err)
		}
		if err := evmoutbound.RecordNonceConsumption(f.db, evmoutbound.ConsumedNonceCheck{
			BlockchainID: f.asset.BlockchainID, Address: sweepTreasuryAddress, Nonce: "2", BlockID: block.ID,
			BlockPosition: reference + 1, BlockHash: block.Hash, ReorgDepth: 1,
		}, 3, "drain-rpc", "a-later-reader"); err != nil {
			t.Fatal(err)
		}
	}}
	held := f.claimTopUpOnce(t, node, 1)
	signed, drifts := f.topUpNonce(t)
	want := []string{fmt.Sprintf("%d/3/1", reference), fmt.Sprintf("%d/3/1", reference+1)}
	if proofs := f.outsideNonceProofs(t); signed != "-" || !heldCleanly(held) || len(drifts) != 1 ||
		strings.Join(proofs, ",") != strings.Join(want, ",") {
		t.Fatalf("top-up signed at %s with holds %v, drifts %v, proofs %v; want it held on its reference %d and "+
			"its own answer kept there beside %v", signed, held, drifts, proofs, reference, want[1])
	}
}

// The reference block reads fewer than the pending count, or goes unread: beside a sunk answer that the count is spent
// the node contradicts itself or says nothing, and with none it has shown nothing spent. The top-up adopts nothing,
// keeps no answer of its own, and waits named.
func TestATopUpAdoptsNothingWhileItsReferenceDoesNotReadThePendingCount(t *testing.T) {
	t.Parallel()
	fewer := uint64(2)
	for name, tc := range map[string]struct {
		node *drainHookedNonceReads
		kept bool
	}{
		"it reads fewer beside a sunk answer": {node: &drainHookedNonceReads{answer: &fewer}, kept: true},
		"it goes unread beside a sunk answer": {node: &drainHookedNonceReads{refuse: true}, kept: true},
		"it reads fewer and nothing is kept":  {node: &drainHookedNonceReads{answer: &fewer}},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			f.outsideNonceAboveTheCursor(t)
			if tc.kept {
				f.keepOutsideNonceProof(t, 4)
			}
			tc.node.drainWorld = f.world
			held := f.claimTopUpOnce(t, tc.node, 4)
			want := 0
			if tc.kept {
				want = 1
			}
			if signed, drifts := f.topUpNonce(t); signed != "-" || !heldCleanly(held) || len(drifts) != 1 ||
				drifts[0] != "3 over 2" || len(f.outsideNonceProofs(t)) != want {
				t.Fatalf("top-up signed at %s with holds %v, drifts %v and proofs %v; want it held under the drift "+
					"3 over 2 with %d proofs", signed, held, drifts, f.outsideNonceProofs(t), want)
			}
		})
	}
}
