package evmoutbound

import (
	"context"
	"math/big"
	"strings"
	"testing"
	"time"

	ethwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/wallet"
	"github.com/devforth/fiatless/application/backend/internal/quarantine"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

// Under All manual the api's database password alone queues a gas top-up to an address that is no deposit: the
// treasury signs nothing, though the wallet manager vouches for the address, and the wallet's asset is set aside.
func TestATopUpItsDepositKeyDoesNotDeriveIsNeverSigned(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	testutil.MustExec(t, f.db, `UPDATE payout_approval_settings SET mode = 'manual'`)
	stranger := ethwallet.NewEthereumWallet(testWallet(t, strings.Repeat("2", 64)).PrivateKey)
	f.wallets.wallets[stranger.GetAddress().Hex()] = stranger
	wallet, topUp, _ := testutil.ForgeGasTopUp(t, f.db, f.blockchainID, "m/44'/60'/0'/0/777777",
		stranger.GetAddress().Hex(), "4")
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000), deposits: map[common.Address]*big.Int{
		*stranger.GetAddress(): new(big.Int)}}
	asRuntime(t, f.preparationFixture, map[uuid.UUID]NodeRPC{f.blockchainID: node},
		func(worker *Worker) { cycle(t, worker, 2) })
	if state := sweepState(t, f.db, topUp); state != "failed/1/deposit_key_mismatch/0/0/deposit_key_mismatch" ||
		len(node.sent) != 0 {
		t.Fatalf("the forged top-up is %s with %d sent, want it ended unsigned", state, len(node.sent))
	}
	if state := testutil.SetAsideState(t, f.db, quarantine.SweepItem, wallet); !strings.HasPrefix(state,
		"operator_attention/") {
		t.Fatalf("the forged wallet's asset is %s, want it set aside for an operator", state)
	}
}

// A stopped process is no mismatch: the top-up goes back to the queue with its attempt refunded.
func TestATopUpWhoseKeyCheckIsInterruptedWaitsRefunded(t *testing.T) {
	t.Parallel()
	f := seedSweepFixture(t)
	source := f.source(t, 13)
	topUp, _ := f.toppedUpSweep(t, source, "0.001", "100", roomyFee)
	node := &fakeOutboundNode{gasPrice: big.NewInt(1_000_000_000)}
	// As the owner: a cancelled context poisons the pinned connection a role switch uses.
	worker, err := newWorker(f.store, "evm-worker-being-stopped", 2*time.Minute, 0, map[uuid.UUID]Network{
		f.blockchainID: {Provider: preparationProviderID, Node: node, Signer: testWallet(t, strings.Repeat("1", 64)),
			DepositKeys: f.keys, Policy: testOutboundPolicy()}})
	if err != nil {
		t.Fatal(err)
	}
	reading, err := worker.readTreasuries(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	execution, err := f.store.claimFundable(t.Context(), worker.owner, worker.leaseDuration,
		[]uuid.UUID{f.blockchainID}, reading)
	if err != nil {
		t.Fatal(err)
	}
	stopped, stop := context.WithCancel(t.Context())
	stop()
	if ended, err := worker.refuseUnderivedTopUp(stopped, worker.networks[f.blockchainID], execution); !ended ||
		err == nil {
		t.Fatalf("an interrupted check answered %v (%v), want the claim deferred", ended, err)
	}
	if state := sweepState(t, f.db, topUp); state != "queued/0/signing_interrupted/0/0/-" ||
		len(node.sent) != 0 {
		t.Fatalf("the top-up is %s, want it queued with its attempt refunded", state)
	}
}
