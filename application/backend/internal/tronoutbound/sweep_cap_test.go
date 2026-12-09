package tronoutbound

import (
	"context"
	"errors"
	"math/big"
	"strconv"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"gorm.io/gorm"
)

// The token fee limit stubEnergy quotes at stubPrices: the cap that holds it beside 400 bytes of bandwidth is exact.
const stubTokenFeeLimitSun = 121_900

// The cap holds the signed fee limit and the bandwidth burned beside it (TRON-03): exactly enough signs it, one sun
// less is stale.
func TestATronTokenSweepsCapHoldsItsFeeLimitAndBandwidthExactly(t *testing.T) {
	t.Parallel()
	exact := int64(stubTokenFeeLimitSun + TRC20TransferBandwidthBytes*1_000)
	for _, test := range []struct {
		cap  int64
		want string
	}{
		{exact, "broadcast - - attempts=1 intents=1 holds=network_fee:0.5219"},
		{exact - 1, "failed sweep_stale sweep_stale attempts=1 intents=0 holds=-"},
	} {
		t.Run(strconv.FormatInt(test.cap, 10), func(t *testing.T) {
			t.Parallel()
			f := newSweepFixture(t)
			token := f.sweepableToken(t)
			wallet, deposit := f.depositWallet(t, 12)
			sweep := f.sweep(t, f.db, sweepRow{asset: token.assetID, wallet: wallet, address: deposit, amount: "5",
				maxFee: test.cap})
			f.sweepCycle(t, &sweepNode{trx: map[string]int64{deposit: test.cap},
				tokens: map[string]int64{deposit: 5_000_000}})
			if got := f.text(t, sweepState, sweep); got != test.want {
				t.Fatalf("a sweep capped at %d sun = %q, want %q", test.cap, got, test.want)
			}
		})
	}
}

// A direct caller cannot sign past the row's cap, nor hold another cap than the row's: nothing is written.
func TestAPreparedTronSweepNeverSignsPastItsRowsCap(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	token := f.sweepableToken(t)
	wallet, deposit := f.depositWallet(t, 13)
	sweep := f.sweep(t, f.db, sweepRow{asset: token.assetID, wallet: wallet, address: deposit, amount: "5",
		maxFee: tokenSweepCapSun})
	sweeps := *f.store
	sweeps.sweeps = true
	execution, err := sweeps.claim(context.Background(), "tron-sweep", f.networks(), time.Minute, outbound.ClaimOptions{})
	if err != nil {
		t.Fatalf("claim the sweep: %v", err)
	}
	signer, err := f.keys.Signer(context.Background(), outbound.DepositKey{
		WalletID: wallet, DerivationPath: f.generator.GetDerivationPath(195, 0, 0, 13), Address: deposit,
	})
	if err != nil {
		t.Fatal(err)
	}
	room := int64(tokenSweepCapSun - TRC20TransferBandwidthBytes*1_000)
	for name, test := range map[string]struct {
		request SigningRequest
		want    error
	}{
		"a fee limit one sun past the cap's room": {SigningRequest{
			MaximumFeeSun: big.NewInt(tokenSweepCapSun), FeeLimitSun: room + 1, BandwidthPerByte: 1_000,
		}, ErrInvalidRequest},
		"a dearer bandwidth beside the whole room": {SigningRequest{
			MaximumFeeSun: big.NewInt(tokenSweepCapSun), FeeLimitSun: room, BandwidthPerByte: 1_001,
		}, ErrInvalidRequest},
		"another cap than the row's": {SigningRequest{
			MaximumFeeSun: big.NewInt(tokenSweepCapSun + 1), FeeLimitSun: room, BandwidthPerByte: 1_000,
		}, ErrNotAdmitted},
	} {
		test.request.Reference = ReferenceBlock{Number: 1, ID: make([]byte, 32)}
		test.request.ExpirationAfter, test.request.ProviderID = time.Minute, "tron-node"
		if _, err := sweeps.PrepareSignedSweep(context.Background(), execution.Lease, signer,
			test.request); !errors.Is(err, test.want) {
			t.Fatalf("%s: PrepareSignedSweep() error = %v, want %v", name, err, test.want)
		}
	}
	if got, want := f.text(t, sweepState, sweep), "signing - - attempts=1 intents=0 holds=-"; got != want {
		t.Fatalf("after the refused signings the sweep = %q, want %q", got, want)
	}
}

// A node that does not answer is back-pressure, never the sweep's fault (DES-01): the claim goes back refunded and
// nothing is signed.
func TestAnUnansweredNodeSpendsNoTronSweepAttempt(t *testing.T) {
	t.Parallel()
	outage := errors.New("connection reset")
	for name, test := range map[string]struct {
		token bool
		node  sweepNode
	}{
		"the deposit's balance":                 {node: sweepNode{readErr: outage}},
		"the token deposit's balances":          {token: true, node: sweepNode{readErr: outage}},
		"the token's simulations of a transfer": {token: true, node: sweepNode{simulateErr: outage}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			f := newSweepFixture(t)
			wallet, deposit := f.depositWallet(t, 16)
			row := sweepRow{asset: f.assetID, wallet: wallet, address: deposit, amount: "4.68", maxFee: nativeSweepCapSun}
			if test.token {
				row.asset, row.amount, row.maxFee = f.sweepableToken(t).assetID, "5", tokenSweepCapSun
			}
			sweep := f.sweep(t, f.db, row)
			node := test.node
			if node.readErr == nil {
				node.trx = map[string]int64{deposit: tokenSweepCapSun}
				node.tokens = map[string]int64{deposit: 5_000_000}
			}
			f.sweepAsRuntime(t, &node, func(worker *SweepWorker) {
				if err := worker.ProcessNext(context.Background()); !errors.Is(err, outage) {
					t.Fatalf("ProcessNext() error = %v, want the node's outage", err)
				}
			})
			if got, want := f.text(t, sweepState, sweep), "queued - rpc_estimate_failed attempts=0 intents=0 holds=-"; got != want {
				t.Fatalf("the sweep = %q, want %q", got, want)
			}
		})
	}
}

// Every sweep pays the bound treasury: a row naming another address is never signed, whatever wrote it, and ends at
// once rather than standing first in line every cycle.
func TestATronSweepToAnotherAddressThanTheTreasuryIsNeverSigned(t *testing.T) {
	t.Parallel()
	f := newSweepFixture(t)
	wallet, deposit := f.depositWallet(t, 14)
	other := f.addressAt(t, 15)
	sweep := f.sweep(t, f.db, sweepRow{asset: f.assetID, wallet: wallet, address: deposit, amount: "4.68",
		maxFee: nativeSweepCapSun})
	// The kind guard admits only the treasury; an update past every trigger stands for a writer that got around it.
	testutil.WithTriggersDisabled(t, f.db, "withdrawals", func(tx *gorm.DB) {
		mustExec(t, tx, `UPDATE withdrawals SET destination_address = ? WHERE id = ?`, other, sweep)
	})
	node := &sweepNode{trx: map[string]int64{deposit: 50_000_000}}
	f.sweepAsRuntime(t, node, func(worker *SweepWorker) {
		if err := worker.ProcessNext(context.Background()); err != nil {
			t.Fatalf("a sweep to another address: ProcessNext() error = %v, want it ended quietly", err)
		}
	})
	ended := outbound.SweepNotAdmittedCode
	if got, want := f.text(t, sweepState, sweep), "failed "+ended+" "+ended+" attempts=1 intents=0 holds=-"; got !=
		want || node.sends != 0 {
		t.Fatalf("the sweep = %q after %d sends, want %q and none", got, node.sends, want)
	}
}
