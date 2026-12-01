package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The drain world behind a provider whose pending count for one account is over the chain's by over, and a pool that
// queues a transaction above the account's next nonce, accepted and never mined while the nonce below is empty.
type nonceGapNode struct {
	*drainWorld
	account common.Address
	mu      sync.Mutex
	over    uint64
	queued  []*types.Transaction
}

func (n *nonceGapNode) PendingNonceAt(ctx context.Context, account common.Address) (uint64, error) {
	pending, err := n.drainWorld.PendingNonceAt(ctx, account)
	n.mu.Lock()
	defer n.mu.Unlock()
	if err != nil || account != n.account {
		return pending, err
	}
	return pending + n.over, nil
}

func (n *nonceGapNode) setOver(over uint64) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.over = over
}

func (n *nonceGapNode) SendRawTransaction(ctx context.Context, wire []byte) (common.Hash, error) {
	var transaction types.Transaction
	if err := transaction.UnmarshalBinary(wire); err != nil {
		return common.Hash{}, err
	}
	sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(drainChainID)), &transaction)
	if err != nil {
		return common.Hash{}, err
	}
	n.drainWorld.mu.Lock()
	next := n.drainWorld.nonces[sender]
	n.drainWorld.mu.Unlock()
	if transaction.Nonce() > next {
		n.mu.Lock()
		n.queued = append(n.queued, &transaction)
		n.mu.Unlock()
		return transaction.Hash(), nil
	}
	return n.drainWorld.SendRawTransaction(ctx, wire)
}

func (n *nonceGapNode) queuedCount() int {
	n.mu.Lock()
	defer n.mu.Unlock()
	return len(n.queued)
}

// The treasury's nonces sorted, from every send the node took.
func (f *drainFixture) treasuryNonces() []uint64 {
	var nonces []uint64
	for _, sent := range f.world.Sent() {
		sender, err := types.Sender(types.LatestSignerForChainID(big.NewInt(drainChainID)), sent)
		if err == nil && sender == common.HexToAddress(sweepTreasuryAddress) {
			nonces = append(nonces, sent.Nonce())
		}
	}
	slices.Sort(nonces)
	return nonces
}

// MC-B (evidence/specula/w2-evm-nonce): the network's first treasury signature is a gas top-up, with no cursor row. It
// counts the missing row as 0, as the payout lane does, so a count one over the chain (a bad provider, or an outside
// transaction pooled and then dropped) holds it named instead of signing it above the empty nonce 0. Once the count is
// the chain's again the top-up and the payout go out at 0 and 1.
func TestTheNetworksFirstTopUpWaitsOnACountAboveTheChain(t *testing.T) {
	f := newDrainFixture(t, 300*time.Millisecond, "FOR NO KEY UPDATE")
	gap := &nonceGapNode{drainWorld: f.world, account: common.HexToAddress(sweepTreasuryAddress), over: 1}
	payout := f.queuePayout(t, "0.01")
	logs := captureSweepLaneLog(t)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		f.sweeps = f.runtimeLane(t, runtime, gap, drainLoadedLease, 64)
		store, err := evmoutbound.NewStore(runtime)
		if err != nil {
			t.Fatal(err)
		}
		payouts, err := evmoutbound.NewWorkerWithConfig(store, evmoutbound.WorkerConfig{
			Owner: "drain-payouts", LeaseDuration: 2 * time.Minute, ObservationTimeout: 15 * time.Second,
			BroadcastTimeout: 15 * time.Second, RetryDelay: 20 * time.Millisecond, ReorgDepth: 64,
		}, map[uuid.UUID]evmoutbound.Network{f.asset.BlockchainID: {
			Provider: "drain-rpc", Node: gap, Signer: sweepFixtureTreasurySigner(t), Policy: testSweepFeePolicy(),
		}})
		if err != nil {
			t.Fatal(err)
		}
		f.run(time.Minute, f.payoutLanes(payouts), func() bool { return strings.Contains(logs.String(), outsideNonceHold) })
		signed, drifts := f.topUpNonce(t)
		if nonces := f.treasuryNonces(); signed != "-" || len(nonces) != 0 || gap.queuedCount() != 0 ||
			len(drifts) != 1 || drifts[0] != "1 over 0" {
			t.Fatalf("top-up signed at %s, treasury sent %v, %d queued above a gap, drifts %v; want nothing signed "+
				"and the drift 1 over 0", signed, nonces, gap.queuedCount(), drifts)
		}
		if report := f.payoutReport(t, payout.ID); report != `payout queued attempts=0 last_error="treasury_nonce_drift" `+
			`failure=""` {
			t.Fatalf("the payout is %s, want it waiting unclaimed and named", report)
		}
		if !strings.Contains(logs.String(), outsideNonceHold) {
			t.Fatalf("logged %s; want the top-up's hold named", logs.String())
		}

		gap.setOver(0)
		f.scanner.start()
		tally := f.run(drainLoadedLease+90*time.Second, f.payoutLanes(payouts), func() bool {
			return f.sweepsSettled(t) && f.payoutConfirmed(t, payout.ID)
		})
		f.scanner.halt()
		signed, drifts = f.topUpNonce(t)
		nonces := f.treasuryNonces()
		report := fmt.Sprintf("top-up signed at %s, treasury sent %v, refused %v, drifts %v\n%s\n%s\ntasks:\n%s",
			signed, nonces, f.world.Refused(), drifts, f.payoutReport(t, payout.ID), f.sweepReport(t), tally)
		if !f.sweepsSettled(t) || !f.payoutConfirmed(t, payout.ID) || len(nonces) != 2 || nonces[0] != 0 ||
			nonces[1] != 1 || len(f.world.Refused()) != 0 || gap.queuedCount() != 0 || len(drifts) != 0 {
			t.Fatalf("once the count is right, want the top-up and the payout at 0 and 1, both settled:\n%s", report)
		}
	})
}

// The treasury's first signature after an outside history, with no cursor row, adopts that history as a later one
// does: held named while its answer at the reference has not sunk, kept as the proof, and signed above it once it has.
func TestTheNetworksFirstTopUpAdoptsAnOutsideHistoryAsALaterOneDoes(t *testing.T) {
	for name, sunk := range map[string]bool{"nothing kept yet": false, "an answer kept that has sunk": true} {
		t.Run(name, func(t *testing.T) {
			f := newDrainFixture(t, time.Second, "FOR UPDATE")
			f.world.minedFromTreasury(t, 1, 3)
			f.world.mu.Lock()
			f.world.nonces[common.HexToAddress(sweepTreasuryAddress)] = 3
			f.world.mu.Unlock()
			if sunk {
				f.keepOutsideNonceProof(t, 4)
			}
			logs := captureSweepLaneLog(t)
			held := f.claimTopUpOnce(t, f.world, 4)
			signed, drifts := f.topUpNonce(t)
			if sunk {
				if signed != "3" || len(held) != 0 || len(drifts) != 0 {
					t.Fatalf("top-up signed at %s with holds %v and drifts %v, want it signed at 3", signed, held, drifts)
				}
				return
			}
			reference := drainChainLength + 1 - drainRequired
			if proofs := f.outsideNonceProofs(t); signed != "-" || !heldCleanly(held) || len(drifts) != 1 ||
				drifts[0] != "3 over 0" || len(proofs) != 1 || proofs[0] != fmt.Sprintf("%d/3/4", reference) {
				t.Fatalf("top-up signed at %s with holds %v, drifts %v, proofs %v; want it held under 3 over 0 with "+
					"its reference's answer kept", signed, held, drifts, proofs)
			}
			want := fmt.Sprintf("blockchain_id=%s pending_nonce=3 next_nonce=0 account_nonce=3", f.asset.BlockchainID)
			if logged := logs.String(); !strings.Contains(logged, outsideNonceHold) || !strings.Contains(logged, want) {
				t.Fatalf("logged %s; want the hold named with %s", logged, want)
			}
		})
	}
}

// An eighth of it is the lane's reservation budget: 3 s, over twice the slowest reserve measured under load.
const drainLoadedLease = 24 * time.Second

const firstLegHold = "an EVM deposit address's first sweep waits"

// The deposit wallet's key signed count transactions mined at position, as an earlier install of the same seed did.
func (f *drainFixture) minedFromWallet(t *testing.T, walletID uuid.UUID, position int64, count uint64) {
	t.Helper()
	signer := sweepFixtureSignerForWallet(t, f.db, walletID)
	to := common.HexToAddress(signer.GetAddress().Hex())
	f.world.mu.Lock()
	defer f.world.mu.Unlock()
	for nonce := range count {
		signed, err := types.SignTx(types.NewTx(&types.LegacyTx{
			Nonce: nonce, GasPrice: big.NewInt(drainGasPrice), Gas: drainNativeGas, To: &to, Value: new(big.Int),
		}), types.LatestSignerForChainID(big.NewInt(drainChainID)), signer.GetPrivateKey())
		if err != nil {
			t.Fatal(err)
		}
		f.world.sent = append(f.world.sent, signed)
		f.world.landed[signed.Hash()] = position
	}
	f.world.nonces[to] = count
}

// MC-B2: a deposit address's first leg, with no cursor row, signs at its pending count only where its nonce at the
// reference block shows the same. A count one over its chain holds the leg named, with no treasury drift row, until the
// count is right; an address an earlier install already used signs at the nonce its history reached.
func TestADepositAddressFirstLegTakesItsNonceFromItsConfirmedBlock(t *testing.T) {
	for name, tc := range map[string]struct {
		over, history, want uint64
	}{
		"a count one over the chain": {over: 1, want: 0},
		"an address used before":     {history: 2, want: 2},
	} {
		t.Run(name, func(t *testing.T) {
			f := newDrainFixture(t, 300*time.Millisecond, "FOR NO KEY UPDATE")
			address := common.HexToAddress(*f.nativeWallet.Address)
			if tc.history > 0 {
				f.minedFromWallet(t, *f.nativeWallet.WalletID, 1, tc.history)
			}
			gap := &nonceGapNode{drainWorld: f.world, account: address, over: tc.over}
			legs := func() []string {
				var nonces []string
				if err := f.db.Raw(`
					SELECT allocation.nonce::text FROM evm_sweep_nonce_allocations AS allocation
					  JOIN evm_sweep_signed_transaction_intents AS intent
					    ON intent.evm_sweep_nonce_allocation_id = allocation.id
					 WHERE allocation.blockchain_id = ? AND allocation.address = ?`,
					f.asset.BlockchainID, strings.ToLower(address.Hex())).Scan(&nonces).Error; err != nil {
					t.Fatal(err)
				}
				return nonces
			}
			nativeSettled := func() bool {
				return f.scalar(t, `SELECT count(*) FROM evm_sweep_items WHERE deposit_wallet_id = ? AND
					chain_asset_id = ? AND status = 'settled'`, f.nativeWallet.ID, f.asset.NativeAssetID) == 1
			}
			logs := captureSweepLaneLog(t)
			testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				// A held claim is claimed again once its lease runs out.
				f.sweeps = f.runtimeLane(t, runtime, gap, drainLoadedLease, 64)
				if tc.over > 0 {
					tally := f.run(time.Minute, nil, func() bool { return strings.Contains(logs.String(), firstLegHold) })
					drifts := f.scalar(t, `SELECT count(*) FROM evm_treasury_nonce_drifts WHERE blockchain_id = ?`,
						f.asset.BlockchainID)
					if signed := legs(); len(signed) != 0 || gap.queuedCount() != 0 || drifts != 0 {
						t.Fatalf("the leg signed at %v with %d queued above a gap and %d drift rows; want it held "+
							"with none\n%s", signed, gap.queuedCount(), drifts, tally)
					}
					want := fmt.Sprintf("address=%s pending_nonce=1 account_nonce=0", strings.ToLower(address.Hex()))
					if logged := logs.String(); !strings.Contains(logged, firstLegHold) ||
						!strings.Contains(logged, want) || !strings.Contains(logged, "DepositsNotSwept") {
						t.Fatalf("logged %s; want the hold named with %s", logged, want)
					}
					gap.setOver(0)
				}
				f.scanner.start()
				tally := f.run(drainLoadedLease+time.Minute, nil, nativeSettled)
				f.scanner.halt()
				if signed := legs(); !nativeSettled() || len(signed) != 1 || signed[0] != fmt.Sprint(tc.want) ||
					len(f.world.Refused()) != 0 || gap.queuedCount() != 0 {
					t.Fatalf("the leg signed at %v (refused %v, %d queued), native settled %v; want it at %d\n%s\n%s",
						signed, f.world.Refused(), gap.queuedCount(), nativeSettled(), tc.want, f.sweepReport(t), tally)
				}
			})
		})
	}
}

// The treasury's pending count answered stale, at the gateway's cursor, and its nonce at a block refused once refuse
// is set, as a backend lacking the block does.
type staleTreasuryNode struct {
	*drainWorld
	mu     sync.Mutex
	stale  *uint64
	refuse bool
}

func (n *staleTreasuryNode) PendingNonceAt(ctx context.Context, account common.Address) (uint64, error) {
	n.mu.Lock()
	stale := n.stale
	n.mu.Unlock()
	if stale != nil && account == common.HexToAddress(sweepTreasuryAddress) {
		return *stale, nil
	}
	return n.drainWorld.PendingNonceAt(ctx, account)
}

func (n *staleTreasuryNode) CallContext(ctx context.Context, result any, method string, args ...any) error {
	n.mu.Lock()
	refuse := n.refuse
	n.mu.Unlock()
	if refuse {
		return errors.New("header not found")
	}
	return n.drainWorld.CallContext(ctx, result, method, args...)
}

func (n *staleTreasuryNode) set(stale *uint64, refuse bool) {
	n.mu.Lock()
	defer n.mu.Unlock()
	n.stale, n.refuse = stale, refuse
}

// MC-A2: a top-up held because its reference showed the cursor's nonce taken keeps that answer, so a later claim
// whose reference read goes unread holds too instead of failing open at the taken nonce. A fresh count adopts it.
func TestATopUpHeldOnATakenNonceStaysHeldWhileItsReferenceGoesUnread(t *testing.T) {
	f := newDrainFixture(t, 300*time.Millisecond, "FOR NO KEY UPDATE")
	// The cursor at 0; an outside treasury transaction took nonce 0 at block 1.
	testutil.MustExec(t, f.db, `
		INSERT INTO evm_account_nonce_states (
			id, blockchain_id, address, next_nonce, observed_pending_nonce, observed_at, version, metadata)
		VALUES (?, ?, ?, 0, 0, clock_timestamp(), 0, '{}'::jsonb)`, uuid.New(), f.asset.BlockchainID, sweepTreasuryAddress)
	f.world.minedFromTreasury(t, 1, 1)
	f.world.mu.Lock()
	f.world.nonces[common.HexToAddress(sweepTreasuryAddress)] = 1
	f.world.mu.Unlock()
	stale := uint64(0)
	node := &staleTreasuryNode{drainWorld: f.world, stale: &stale}
	logs := captureSweepLaneLog(t)
	testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
		f.sweeps = f.runtimeLane(t, runtime, node, 6*time.Second, 4)
		f.run(30*time.Second, nil, func() bool { _, drifts := f.topUpNonce(t); return len(drifts) > 0 })
		reference := drainChainLength + 1 - drainRequired
		var proofs []string
		if err := f.db.Raw(`SELECT block_position || '/' || account_nonce || '/' || followed_reorg_depth
			FROM evm_nonce_consumption_proofs WHERE blockchain_id = ? AND address = ? AND nonce = 0`,
			f.asset.BlockchainID, sweepTreasuryAddress).Scan(&proofs).Error; err != nil {
			t.Fatal(err)
		}
		if _, drifts := f.topUpNonce(t); len(drifts) != 1 || drifts[0] != "1 over 0" ||
			strings.Join(proofs, ",") != fmt.Sprintf("%d/1/4", reference) {
			t.Fatalf("drifts %v, proofs %v; want the reference's 1 over the cursor 0 named and kept", drifts, proofs)
		}

		node.set(&stale, true)
		before := logs.Len()
		tally := f.run(15*time.Second, nil, func() bool { return strings.Contains(logs.String()[before:], "went unread") })
		signed, drifts := f.topUpNonce(t)
		if signed != "-" || len(f.world.Refused()) != 0 || len(drifts) != 1 || drifts[0] != "1 over 0" {
			t.Fatalf("top-up signed at %s, refused %v, drifts %v; want it held while the reference goes unread\n%s",
				signed, f.world.Refused(), drifts, tally)
		}
		unread := logs.String()[before:]
		want := fmt.Sprintf("pending_nonce=0 account_nonce=1 next_nonce=0 block_position=%d", reference)
		if !strings.Contains(unread, "went unread") || !strings.Contains(unread, want) {
			t.Fatalf("logged %s while unread; want the outage and the hold named with %s", unread, want)
		}

		node.set(nil, false)
		f.scanner.start()
		tally = f.run(60*time.Second, nil, func() bool { return f.sweepsSettled(t) })
		f.scanner.halt()
		if signed, _ := f.topUpNonce(t); !f.sweepsSettled(t) || signed != "1" || len(f.world.Refused()) != 0 {
			t.Fatalf("top-up signed at %s, refused %v; want it adopted at 1 and the sweeps settled\n%s\n%s", signed,
				f.world.Refused(), f.sweepReport(t), tally)
		}
	})
}
