package sweeps

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"math/big"
	"strings"
	"testing"

	chainevm "github.com/devforth/fiatless/application/backend/internal/chainsync/evm"
	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
)

// A node where one address's own transfers, or those to it, take more gas. The GasPriceOracle's own address, and no
// other, answers the L1 fee.
type dearNode struct {
	*plannerEVMNode
	dear            common.Address
	gasFrom, gasTo  uint64
	l1Fee           int64
	l1FeesAskedFrom map[common.Address]int
}

func (n *dearNode) EstimateGasAtCanonicalHash(ctx context.Context, call ethereum.CallMsg, block common.Hash) (
	uint64, error,
) {
	switch {
	case call.From == n.dear && n.gasFrom > 0:
		return n.gasFrom, nil
	case *call.To == n.dear && n.gasTo > 0:
		return n.gasTo, nil
	}
	return n.plannerEVMNode.EstimateGasAtCanonicalHash(ctx, call, block)
}

func (n *dearNode) CallAtCanonicalHash(ctx context.Context, call ethereum.CallMsg, block common.Hash) ([]byte, error) {
	if *call.To != chainevm.GasPriceOracleAddress {
		return n.plannerEVMNode.CallAtCanonicalHash(ctx, call, block)
	}
	if bytes.HasPrefix(call.Data, chainevm.OperatorFeeCall(0)[:4]) {
		return make([]byte, 32), nil
	}
	n.l1FeesAskedFrom[call.From]++
	return common.LeftPadBytes(big.NewInt(n.l1Fee).Bytes(), 32), nil
}

// A fee over the operator's own ceiling is that wallet's wait, not a silent node: the first wallet of the pass gets
// fee_above_cap, the pass goes on to the second, and the next automatic pass asks the node nothing about the first.
func TestAnEVMFeeOverTheNetworksCeilingHoldsItsOwnWalletAlone(t *testing.T) {
	t.Parallel()
	// Every gas price is 20 wei: 100,000 gas costs 2,000,000.
	ceilings := map[string]struct {
		gas       uint64
		total, l1 int64
	}{
		"gas limit":                 {gas: 300_001, total: 1e18},
		"total fee":                 {gas: 100_000, total: 1_500_000},
		"total fee with its L1 fee": {gas: 100_000, total: 3_000_000, l1: 1_200_000},
	}
	for leg, native := range map[string]int64{"the coin": 25, "a token": 25, "a token's gas top-up": 0} {
		for name, ceiling := range ceilings {
			t.Run(leg+" over the "+name, func(t *testing.T) {
				t.Parallel()
				f := newPlannerFixture(t, evmPlannerSeed())
				asset, amount := f.token, "9"
				if leg == "the coin" {
					asset, amount = f.native, "25"
				}
				f.sweepOnly(t, asset)
				dear, dearAddress := f.wallet(t)
				other, otherAddress := f.wallet(t)
				// A pass goes by the wallet's id.
				if other.String() < dear.String() {
					dear, dearAddress, other, otherAddress = other, otherAddress, dear, dearAddress
				}
				f.credit(t, dear, asset, amount)
				f.credit(t, other, asset, amount)
				node := &dearNode{plannerEVMNode: newPlannerEVMNode(f.seed.treasury), dear: common.HexToAddress(dearAddress),
					l1Fee: ceiling.l1, l1FeesAskedFrom: map[common.Address]int{}}
				node.native[node.dear], node.native[common.HexToAddress(otherAddress)] = ether(native), ether(25)
				node.tokens[node.dear], node.tokens[common.HexToAddress(otherAddress)] = units(9_000_000), units(9_000_000)
				if native == 0 {
					node.gasTo = ceiling.gas
				} else {
					node.gasFrom = ceiling.gas
				}
				family := f.evmFamily(node.plannerEVMNode)
				family.Node, family.Network.OPStack = node, ceiling.l1 > 0
				family.Network.Policy.MaximumGasLimit = 300_000
				family.Network.Policy.MaximumTotalFeeAtomic = big.NewInt(ceiling.total)
				f.tick(t, family)
				if rows := f.rows(t); len(rows) != 1 || len(rowsFrom(rows, other, "sweep")) != 1 {
					t.Fatalf("behind a wallet over the %s the pass queued %+v, want the second wallet's sweep alone", name, rows)
				}
				if got := f.verdict(t, dear, asset); got != string(VerdictFeeAboveCap) {
					t.Fatalf("the wallet over the %s has the verdict %q, want %s", name, got, VerdictFeeAboveCap)
				}
				if asked := node.l1FeesAskedFrom[node.dear]; (asked > 0) != (ceiling.l1 > 0) {
					t.Fatalf("premise: the L1 fee was asked %d times for the refused wallet", asked)
				}

				reads := node.reads
				f.tick(t, family)
				if rows := f.rows(t); node.reads != reads || len(rows) != 1 {
					t.Fatalf("the next automatic pass read the node %d more times and left %+v, want no read and no new row",
						node.reads-reads, rows)
				}
			})
		}
	}
}

// A node that shows less than the ledger gives no verdict, this one included: it would hold the wallet for an hour.
func TestAFeeOverTheCeilingFromANodeBehindTheLedgerIsNoVerdict(t *testing.T) {
	t.Parallel()
	plan, err := answered(Candidate{Confirmed: units(9)}, Plan{}, nodeError(evmoutbound.ErrFeeOverCeiling), units(8))
	if !errors.Is(err, ErrBehindLedger) {
		t.Fatalf("a node behind the ledger answers %q (%v), want a wait for the node", plan.Verdict, err)
	}
}

// Sweep now prices an address held for its fee again, so a raised limit takes effect at the operator's word; the
// automatic passes wait the hour out.
func TestSweepNowPricesAnAddressAgainOnceItsFeeLimitIsRaised(t *testing.T) {
	t.Parallel()
	for _, seed := range []plannerSeed{evmPlannerSeed(), tronPlannerSeed()} {
		t.Run(seed.name, func(t *testing.T) {
			t.Parallel()
			f := newPlannerFixture(t, seed)
			f.sweepOnly(t, f.token)
			wallet, address := f.wallet(t)
			f.credit(t, wallet, f.token, "9")
			raised := f.family(map[string]*big.Int{address: ether(25)}, map[string]*big.Int{address: units(9_000_000)})
			low := raised
			switch family := raised.(type) {
			case EVMFamily:
				family.Network.Policy.MaximumGasLimit = 1
				low = family
			case TronFamily:
				family.FeeLimitSun = 1
				low = family
			}
			f.tick(t, low)
			outcome, err := f.planner(t, low).RunNow(context.Background(), f.network)
			if err != nil || len(outcome.Queued) != 0 || outcome.Reasons[ReasonFeeAboveCap] != 1 ||
				f.verdict(t, wallet, f.token) != string(VerdictFeeAboveCap) {
				t.Fatalf("under the low limit Sweep now answers %+v (%v), want fee_above_cap and its verdict", outcome, err)
			}
			f.tick(t, raised)
			if rows := f.rows(t); len(rows) != 0 {
				t.Fatalf("within the hour an automatic pass queued %+v, want none", rows)
			}
			outcome, err = f.planner(t, raised).RunNow(context.Background(), f.network)
			if rows := f.rows(t); err != nil || len(outcome.Queued) != 1 || len(rowsFrom(rows, wallet, "sweep")) != 1 {
				t.Fatalf("under the raised limit Sweep now answers %+v (%v) with the rows %+v, want the sweep", outcome, err,
					rows)
			}
		})
	}
}

func processLog(t *testing.T) *bytes.Buffer {
	t.Helper()
	logs := new(bytes.Buffer)
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return logs
}

// The network's fee per gas is every wallet's: over its limit the pass stops at the first, says fee_above_cap and names
// the limit in the log, never the node. No wallet gets a verdict, so the next pass sweeps once the fee fell. Not
// parallel: it takes the process's log.
func TestAFeePerGasOverTheNetworksCeilingStopsThePassWithNoVerdict(t *testing.T) {
	logs := processLog(t)
	f := newPlannerFixture(t, evmPlannerSeed())
	f.sweepOnly(t, f.native)
	node := newPlannerEVMNode(f.seed.treasury)
	for range 2 {
		wallet, address := f.wallet(t)
		f.credit(t, wallet, f.native, "25")
		node.native[common.HexToAddress(address)] = ether(25)
	}
	family := f.evmFamily(node)
	family.Network.Policy.MaximumFeePerGasAtomic = big.NewInt(node.gasPrice)
	node.gasPrice++
	outcome, err := f.planner(t, family).RunNow(context.Background(), f.network)
	if err != nil || len(outcome.Queued) != 0 || len(outcome.Reasons) != 1 || outcome.Reasons[ReasonFeeAboveCap] != 1 ||
		node.reads != 1 {
		t.Fatalf("over the fee per gas Sweep now answers %+v (%v) after %d reads, want one fee_above_cap after one", outcome,
			err, node.reads)
	}
	if verdicts := f.count(t, `SELECT count(*) FROM sweep_verdicts`); verdicts != 0 {
		t.Fatalf("over the fee per gas the pass wrote %d verdicts, want none", verdicts)
	}
	if text := logs.String(); !strings.Contains(text, ErrNetworkFeeOverLimit.Error()) ||
		strings.Contains(text, "did not answer") {
		t.Fatalf("the log does not name the limit alone:\n%s", text)
	}
	node.gasPrice--
	f.tick(t, family)
	if rows := f.rows(t); len(rows) != 2 {
		t.Fatalf("once the fee fell the next pass queued %+v, want both sweeps", rows)
	}
}

// A held payment whose send is over a ceiling is not the shop's to answer again: it stays on its way, the log names
// why, and it goes out once after the limit is raised. Not parallel: it takes the process's log.
func TestAHeldPaymentOverTheFeeCeilingGoesOnceTheLimitIsRaised(t *testing.T) {
	for name, ceiling := range map[string]struct {
		low, raised func(*evmoutbound.NetworkPolicy)
		logged      string
	}{
		"gas limit": {
			low:    func(policy *evmoutbound.NetworkPolicy) { policy.MaximumGasLimit = 200_000 },
			raised: func(policy *evmoutbound.NetworkPolicy) { policy.MaximumGasLimit = 800_000 },
			logged: "reason=" + string(VerdictFeeAboveCap),
		},
		"fee per gas": {
			low:    func(policy *evmoutbound.NetworkPolicy) { policy.MaximumFeePerGasAtomic = big.NewInt(19) },
			raised: func(policy *evmoutbound.NetworkPolicy) { policy.MaximumFeePerGasAtomic = big.NewInt(20) },
			logged: ErrNetworkFeeOverLimit.Error(),
		},
	} {
		t.Run(name, func(t *testing.T) {
			logs := processLog(t)
			f := newPlannerFixture(t, evmPlannerSeed())
			wallet, address := f.wallet(t)
			payment := f.heldPayment(t, wallet, f.token, "9")
			f.sendTo(t, payment, evmShopAddress)
			// The gas top-up of an address Ethereum has never seen, from the Amsterdam fork on.
			node := &dearNode{plannerEVMNode: newPlannerEVMNode(f.seed.treasury), dear: common.HexToAddress(address),
				gasTo: 207_391}
			node.tokens[node.dear] = units(9_000_000)
			family := f.evmFamily(node.plannerEVMNode)
			family.Node = node
			ceiling.low(&family.Network.Policy)
			f.tick(t, family)
			if got, rows := f.held(t, payment), f.rows(t); got != "sending/"+evmShopAddress || len(rows) != 0 {
				t.Fatalf("over the ceiling the held payment is %s with the rows %+v, want it on its way and none", got, rows)
			}
			if !strings.Contains(logs.String(), ceiling.logged) {
				t.Fatalf("the log does not name the ceiling:\n%s", logs.String())
			}
			ceiling.raised(&family.Network.Policy)
			f.tick(t, family)
			f.tick(t, family)
			if got, sends := f.held(t, payment), f.sends(t, payment); got != "sending/"+evmShopAddress ||
				sends != "queued/"+evmShopAddress+"/9000000" {
				t.Fatalf("under the raised limit the held payment is %s with the sends %q, want one", got, sends)
			}
		})
	}
}
