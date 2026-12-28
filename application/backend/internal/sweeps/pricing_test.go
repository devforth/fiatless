package sweeps

import (
	"context"
	"errors"
	"math/big"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/solanaoutbound"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"
	"github.com/devforth/fiatless/application/backend/internal/xrploutbound"

	"github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

var pricingStart = time.Date(2026, 11, 27, 12, 0, 0, 0, time.UTC)

func pricingClock() (time.Time, error) { return pricingStart, nil }

const (
	tronTreasury = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	tronSource   = "TJCnKsPa7y5okkXvQAidZBzqx3QyQ6sxMW"
	tronToken    = "TXLAQ63Xg1NAzckPwKHvzw7CSEmLMEqcdj"
)

// Counts every read, so a holding that needs no fee is shown to ask the node nothing.
type fakeTronNode struct {
	reference string
	prices    tronoutbound.FeePrices
	own, held tronoutbound.Energy
	// The treasury never held TRX.
	unopened bool
	calls    int
}

func (n *fakeTronNode) AccountBalanceAtHead(context.Context, string) (*big.Int, error) {
	n.calls++
	if n.unopened {
		return new(big.Int), nil
	}
	return big.NewInt(1), nil
}

func (n *fakeTronNode) NetworkReference(context.Context) (string, error) {
	n.calls++
	return n.reference, nil
}

func (n *fakeTronNode) FeePricesAtHead(context.Context) (tronoutbound.FeePrices, error) {
	n.calls++
	return n.prices, nil
}

func (n *fakeTronNode) EstimateEnergyAtHead(_ context.Context, _, _ string, data []byte) (tronoutbound.Energy, error) {
	n.calls++
	if len(data) > 68 {
		return n.held, nil
	}
	return n.own, nil
}

func (n *fakeTronNode) EnergyFactorAtHead(context.Context, string) (int64, error) {
	n.calls++
	return 0, nil
}

func newFakeTronNode() *fakeTronNode {
	return &fakeTronNode{
		reference: "0xcd8690dc",
		prices: tronoutbound.FeePrices{
			BandwidthPerByte: 1000, EnergyPerUnit: 210, AccountCreationSun: 1_100_000, EnergyMaxFactor: 34_000,
		},
		own: tronoutbound.Energy{Used: 14_000}, held: tronoutbound.Energy{Used: 29_000},
	}
}

func tronNetwork() ReferenceNetwork {
	return ReferenceNetwork{BlockchainID: uuid.New(), Reference: "0xcd8690dc"}
}

func holding(ceiling, minimum, retain int64) Holding {
	return Holding{
		Source: tronSource, Treasury: tronTreasury, Destination: tronTreasury, BlockHash: "0xblock", BlockPosition: 7,
		Ceiling: units(ceiling), Minimum: units(minimum), Retain: units(retain),
	}
}

// validTronNativePlan's conservation: a Tron source burns its own bandwidth, so ceiling = retain + fee + amount, the
// fee a transfer's bandwidth and, only to a treasury that never held TRX, the activation its transfer pays.
func TestATronNativeSweepPaysItsOwnBandwidthOutOfTheBalance(t *testing.T) {
	t.Parallel()
	bandwidth := TronNativeTransferBytes * 1000
	for _, c := range []struct {
		name                     string
		ceiling, minimum, retain int64
		want                     Verdict
		priced                   bool
	}{
		{"a funded wallet", 50_000_000, 1_000_000, 0, VerdictTransfer, true},
		{"a retain kept back", 50_000_000, 1_000_000, 5_000_000, VerdictTransfer, true},
		{"the fee takes it to its minimum", 1_000_000 + bandwidth, 1_000_000, 0, VerdictBelowThreshold, true},
		{"at its minimum before any fee", 1_000_000, 1_000_000, 0, VerdictBelowThreshold, false},
		{"an empty wallet", 0, 1_000_000, 0, VerdictZeroBalance, false},
	} {
		node := newFakeTronNode()
		plan, err := PriceTronNative(context.Background(), node, tronNetwork(), holding(c.ceiling, c.minimum, c.retain),
			pricingClock)
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if plan.Verdict != c.want || (plan.Quote != nil) != c.priced || (node.calls > 0) != c.priced {
			t.Fatalf("%s: verdict %s, quoted %t after %d node reads; want %s, quoted %t", c.name, plan.Verdict,
				plan.Quote != nil, node.calls, c.want, c.priced)
		}
		if !c.priced {
			continue
		}
		if plan.MaxFee.Cmp(units(bandwidth)) != 0 || plan.Quote.StartedAt != pricingStart ||
			plan.Quote.BlockHash != "0xblock" || plan.Quote.BlockPosition != 7 {
			t.Fatalf("%s: fee %s quoted %+v, want the bandwidth %d at the holding's block", c.name, plan.MaxFee,
				plan.Quote, bandwidth)
		}
		if c.want != VerdictTransfer {
			continue
		}
		spent := new(big.Int).Add(units(c.retain), plan.MaxFee)
		if spent.Add(spent, plan.Amount).Cmp(units(c.ceiling)) != 0 || len(plan.Legs) != 1 ||
			plan.Legs[0].Value.Cmp(plan.Amount) != 0 {
			t.Fatalf("%s: retain, fee and amount %s spend %s of %d", c.name, plan.Amount, spent, c.ceiling)
		}
	}
	node := newFakeTronNode()
	node.unopened = true
	plan, err := PriceTronNative(context.Background(), node, tronNetwork(), holding(50_000_000, 1_000_000, 0),
		pricingClock)
	fee := bandwidth + node.prices.AccountCreationSun
	if err != nil || plan.MaxFee.Cmp(units(fee)) != 0 || plan.Amount.Cmp(units(50_000_000-fee)) != 0 {
		t.Fatalf("a sweep to a treasury that never held TRX moves %s at %s (%v), want %d left for its fee", plan.Amount,
			plan.MaxFee, err, fee)
	}
}

// A Tron token's source pays its leg from its own TRX: the treasury tops up exactly what it lacks, priced as the
// activation it pays, and the hold covers both legs.
func TestATronTokenSweepTopsUpWhatTheSourceLacks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	node := newFakeTronNode()
	data, err := tronoutbound.TRC20TransferData(tronTreasury, units(9_000_000))
	if err != nil {
		t.Fatal(err)
	}
	tokenFee, err := QuoteTronTRC20Transfer(ctx, node, node.prices, tronSource, tronToken, data)
	if err != nil {
		t.Fatal(err)
	}
	activation, err := TronMaximumFeeSun(TronAccountActivatingTransferRequirement(), node.prices)
	if err != nil {
		t.Fatal(err)
	}
	for _, native := range []int64{0, tokenFee - 1, tokenFee, tokenFee + 1} {
		token := holding(9_000_000, 1_000_000, 0)
		token.Token, token.NativeCeiling = tronToken, units(native)
		plan, err := PriceTronTRC20(ctx, newFakeTronNode(), tronNetwork(), 0, token, pricingClock)
		if err != nil {
			t.Fatalf("native %d: %v", native, err)
		}
		transfer := plan.Legs[len(plan.Legs)-1]
		if plan.Verdict != VerdictTransfer || plan.Amount.Cmp(units(9_000_000)) != 0 ||
			transfer.Kind != LegTransfer || transfer.MaxFee.Cmp(units(tokenFee)) != 0 || string(transfer.Data) != string(data) {
			t.Fatalf("native %d: the token leg is %+v of a %s plan", native, transfer, plan.Verdict)
		}
		lacks := tokenFee - native
		if lacks <= 0 {
			if len(plan.Legs) != 1 || plan.MaxFee.Cmp(units(tokenFee)) != 0 {
				t.Fatalf("native %d covers the %d fee, yet the plan holds %s over %d legs", native, tokenFee,
					plan.MaxFee, len(plan.Legs))
			}
			continue
		}
		topUp := plan.Legs[0]
		if len(plan.Legs) != 2 || topUp.Kind != LegGasTopUp || topUp.Value.Cmp(units(lacks)) != 0 ||
			topUp.From != tronTreasury || topUp.To != tronSource || topUp.MaxFee.Cmp(units(activation)) != 0 ||
			plan.MaxFee.Cmp(units(tokenFee+activation)) != 0 {
			t.Fatalf("native %d: top-up %+v and a hold of %s, want %d topped up at %d and %d held", native, topUp,
				plan.MaxFee, lacks, activation, tokenFee+activation)
		}
	}
	// Past the payouts' fee limit the token waits uncharged.
	token := holding(9_000_000, 1_000_000, 0)
	token.Token, token.NativeCeiling = tronToken, units(0)
	if _, err := PriceTronTRC20(ctx, newFakeTronNode(), tronNetwork(), 1, token, pricingClock); !errors.Is(err,
		ErrTronTokenLegOverTheFeeLimit) {
		t.Fatalf("a leg over the fee limit was priced: %v", err)
	}
}

type fakeSolanaNode struct {
	reference string
	rent      int64
	calls     int
}

func (n *fakeSolanaNode) NetworkReference(context.Context) (string, error) {
	n.calls++
	return n.reference, nil
}

func (n *fakeSolanaNode) TokenAccountRentLamports(context.Context, string, string) (int64, error) {
	n.calls++
	return n.rent, nil
}

func (n *fakeSolanaNode) Treasury(context.Context, string) (solanaoutbound.TreasuryBalance, error) {
	n.calls++
	return solanaoutbound.TreasuryBalance{RentExemptLamports: 890_880, TokenAccountRentLamports: 2_039_280}, nil
}

// validSolanaNativePlan's conservation: the treasury pays the fee as fee payer, so ceiling = retain + amount, and the
// fee is held apart, two signatures.
func TestASolanaNativeSweepMovesTheWholeBalanceAboveItsRetain(t *testing.T) {
	t.Parallel()
	network := ReferenceNetwork{BlockchainID: uuid.New(), Reference: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1"}
	for _, c := range []struct {
		ceiling, retain int64
		want            Verdict
	}{
		{1_000_000_000, 0, VerdictTransfer}, {1_000_000_000, 890_880, VerdictTransfer},
		{1_000_000, 0, VerdictBelowThreshold}, {0, 0, VerdictZeroBalance},
	} {
		node := &fakeSolanaNode{reference: network.Reference}
		plan, err := PriceSolanaNative(context.Background(), node, network, 5_000, holding(c.ceiling, 1_000_000, c.retain),
			pricingClock)
		if err != nil || plan.Verdict != c.want {
			t.Fatalf("ceiling %d: %s (%v), want %s", c.ceiling, plan.Verdict, err, c.want)
		}
		if c.want != VerdictTransfer {
			continue
		}
		spent := new(big.Int).Add(units(c.retain), plan.Amount)
		if spent.Cmp(units(c.ceiling)) != 0 || plan.MaxFee.Cmp(units(2*5_000)) != 0 {
			t.Fatalf("ceiling %d: retain and amount %s spend %s, fee %s; want the ceiling and 10000 held apart",
				c.ceiling, plan.Amount, spent, plan.MaxFee)
		}
	}
}

// A Solana token's single leg holds the two signatures and, while the treasury's token account is missing, its rent.
func TestASolanaTokenSweepHoldsTheTreasuryAccountsRent(t *testing.T) {
	t.Parallel()
	network := ReferenceNetwork{BlockchainID: uuid.New(), Reference: "EtWTRABZaYq6iMfeYKouRu166VU2xqa1"}
	for _, rent := range []int64{0, 2_039_280} {
		token := holding(5_000_000, 1_000_000, 0)
		token.Token, token.TokenDecimals = "4zMMC9srt5Ri5X14GAgXhaHii3GnPAEERYPJgZJDncDU", 6
		plan, err := PriceSolanaSPL(context.Background(), &fakeSolanaNode{reference: network.Reference, rent: rent},
			network, 5_000, token, pricingClock)
		if err != nil || plan.Verdict != VerdictTransfer || len(plan.Legs) != 1 ||
			plan.MaxFee.Cmp(units(10_000+rent)) != 0 || plan.Legs[0].MaxFee.Cmp(plan.MaxFee) != 0 {
			t.Fatalf("rent %d: %+v (%v), want one leg holding %d", rent, plan, err, 10_000+rent)
		}
	}
}

// validXRPLNativePlan's conservation: the source burns the fee and keeps its reserve inside the retain, so ceiling =
// retain + reserve + fee + amount, and an account holding only its reserve is never swept.
func TestAnXRPLSweepKeepsTheReserveAndBurnsItsFee(t *testing.T) {
	t.Parallel()
	network := ReferenceNetwork{BlockchainID: uuid.New(), Reference: "1"}
	const reserve, fee = 1_200_000, 12
	for _, c := range []struct {
		ceiling, retain int64
		want            Verdict
	}{
		{25_000_000, 0, VerdictTransfer}, {25_000_000, 500_000, VerdictTransfer},
		{reserve + 1_000_000, 0, VerdictBelowThreshold}, {reserve, 0, VerdictBelowThreshold},
	} {
		retain, err := XRPLRetainDrops(units(c.retain), reserve)
		if err != nil {
			t.Fatal(err)
		}
		account := holding(c.ceiling, 1_000_000, 0)
		account.Retain = retain
		plan, err := PriceXRPLNative(context.Background(), &fakeSolanaNode{reference: "1"}, network, fee, account,
			pricingClock)
		if err != nil || plan.Verdict != c.want {
			t.Fatalf("ceiling %d: %s (%v), want %s", c.ceiling, plan.Verdict, err, c.want)
		}
		if c.want != VerdictTransfer {
			continue
		}
		spent := new(big.Int).Add(units(c.retain+reserve+fee), plan.Amount)
		if spent.Cmp(units(c.ceiling)) != 0 || plan.MaxFee.Cmp(units(fee)) != 0 {
			t.Fatalf("ceiling %d: retain, reserve, fee and amount %s spend %s", c.ceiling, plan.Amount, spent)
		}
	}
	if _, err := XRPLRetainDrops(units(0), 0); !errors.Is(err, ErrXRPLReserveUnobserved) {
		t.Fatalf("an unobserved reserve priced a retain: %v", err)
	}
}

// An unfunded address holds nothing; one the ledger credited cannot be missing.
func TestAnUnfundedXRPLAddressIsAZeroBalanceUnlessTheLedgerCreditedIt(t *testing.T) {
	t.Parallel()
	missing := errors.Join(errors.New("rippled"), xrploutbound.ErrAccountNotFound)
	if unfunded, err := XRPLUnfunded(missing, units(0)); !unfunded || err != nil {
		t.Fatalf("an unfunded address read %t (%v), want a zero balance", unfunded, err)
	}
	if unfunded, err := XRPLUnfunded(missing, units(1)); !unfunded || !errors.Is(err, ErrXRPLBalanceBehindLedger) {
		t.Fatalf("a credited address read as unfunded %t (%v), want the node behind", unfunded, err)
	}
	if unfunded, err := XRPLUnfunded(nil, units(1)); unfunded || err != nil {
		t.Fatalf("a funded address read as unfunded %t (%v)", unfunded, err)
	}
}

// The Solana fee payer pays a consolidation only above its rent-exempt minimum and what sweeps and payouts hold.
func TestTheSolanaFeePayerIsShortBelowItsMinimumAndItsHolds(t *testing.T) {
	t.Parallel()
	rentExempt, held, fee := units(890_880), units(1_000_000), int64(10_000)
	need := int64(890_880 + 1_000_000 + 10_000)
	room, shortfall := FeePayerRoom(units(need), rentExempt, held, fee)
	if shortfall != nil || room.Cmp(held) != 0 {
		t.Fatalf("exactly enough left room %v and shortfall %v, want the holds' %s as room", room, shortfall, held)
	}
	room, shortfall = FeePayerRoom(units(need-1), rentExempt, held, fee)
	if room != nil || shortfall == nil || shortfall.Cmp(units(1)) != 0 {
		t.Fatalf("a lamport short left room %v and shortfall %v, want a shortfall of 1", room, shortfall)
	}
}

// Counts every read; answers a legacy chain (no base fee) at a flat gas price.
type fakeEVMNode struct {
	chainID      int64
	gasPrice     int64
	nativeGas    uint64
	tokenGas     uint64
	newHolderGas uint64
	calls        int
}

func (n *fakeEVMNode) ChainID(context.Context) (*big.Int, error) {
	n.calls++
	return big.NewInt(n.chainID), nil
}

func (n *fakeEVMNode) CanonicalHeaderAtHash(_ context.Context, _ common.Hash, position int64) (int64, *big.Int, error) {
	n.calls++
	return position, nil, nil
}

func (n *fakeEVMNode) CodeAtCanonicalHash(context.Context, common.Address, common.Hash) ([]byte, error) {
	n.calls++
	return []byte{}, nil
}

func (n *fakeEVMNode) EstimateGasAtCanonicalHash(_ context.Context, call ethereum.CallMsg, _ common.Hash) (uint64, error) {
	n.calls++
	switch {
	case len(call.Data) == 0:
		return n.nativeGas, nil
	case len(call.Data) > 68:
		return n.newHolderGas, nil
	}
	return n.tokenGas, nil
}

func (n *fakeEVMNode) CallAtCanonicalHash(context.Context, ethereum.CallMsg, common.Hash) ([]byte, error) {
	n.calls++
	ok := make([]byte, 32)
	ok[31] = 1
	return ok, nil
}

func (n *fakeEVMNode) SuggestGasPrice(context.Context) (*big.Int, error) {
	n.calls++
	return big.NewInt(n.gasPrice), nil
}

func (n *fakeEVMNode) SuggestGasTipCap(context.Context) (*big.Int, error) {
	n.calls++
	return big.NewInt(n.gasPrice), nil
}

func evmNetwork() EVMNetwork {
	return EVMNetwork{
		BlockchainID: uuid.New(), ChainID: 11155111, FeePolicy: models.WithdrawalFeePolicyNormal,
		Policy: evmoutbound.NetworkPolicy{
			GasHeadroomBPS: 10_000, BaseFeeHeadroomBPS: 10_000, SlowFeeMultiplierBPS: 10_000,
			NormalFeeMultiplierBPS: 10_000, FastFeeMultiplierBPS: 10_000, MaximumGasLimit: 1_000_000,
			MaximumFeePerGasAtomic: big.NewInt(1_000_000_000_000), MaximumTotalFeeAtomic: big.NewInt(1e18),
		},
	}
}

func evmHolding(ceiling, minimum, retain int64) Holding {
	return Holding{
		Source: "0x1111111111111111111111111111111111111111", Treasury: "0x2222222222222222222222222222222222222222",
		Destination: "0x2222222222222222222222222222222222222222",
		BlockHash:   "0xAB", BlockPosition: 9, Ceiling: units(ceiling), Minimum: units(minimum), Retain: units(retain),
	}
}

// An EVM native sweep pays its own gas: ceiling = retain + gas ceiling + amount, quoted at the holding's block.
func TestAnEVMNativeSweepPaysItsGasCeilingOutOfTheBalance(t *testing.T) {
	t.Parallel()
	for _, c := range []struct {
		ceiling, minimum, retain int64
		want                     Verdict
		priced                   bool
	}{
		{1e16, 1e15, 0, VerdictTransfer, true}, {1e16, 1e15, 1e15, VerdictTransfer, true},
		{1e15 + 21_000*20, 1e15, 0, VerdictBelowThreshold, true}, {1e15, 1e15, 0, VerdictBelowThreshold, false},
	} {
		node := &fakeEVMNode{chainID: 11155111, gasPrice: 20, nativeGas: 21_000}
		plan, err := PriceEVMNative(context.Background(), node, evmNetwork(), evmHolding(c.ceiling, c.minimum, c.retain),
			pricingClock)
		if err != nil || plan.Verdict != c.want || (plan.Quote != nil) != c.priced || (node.calls > 0) != c.priced {
			t.Fatalf("ceiling %d: %s quoted %t after %d reads (%v), want %s quoted %t", c.ceiling, plan.Verdict,
				plan.Quote != nil, node.calls, err, c.want, c.priced)
		}
		if !c.priced {
			continue
		}
		leg := plan.Legs[0]
		if leg.EVM == nil || plan.MaxFee.Cmp(new(big.Int).Add(leg.EVM.MaximumFeeAtomic, leg.RollupFee)) != 0 ||
			plan.Quote.BlockHash != "0xab" || plan.Quote.BlockPosition != 9 {
			t.Fatalf("ceiling %d: fee %s of leg %+v quoted %+v", c.ceiling, plan.MaxFee, leg, plan.Quote)
		}
		if c.want == VerdictTransfer {
			spent := new(big.Int).Add(units(c.retain), plan.MaxFee)
			if spent.Add(spent, plan.Amount).Cmp(units(c.ceiling)) != 0 {
				t.Fatalf("ceiling %d: retain, fee and amount %s spend %s", c.ceiling, plan.Amount, spent)
			}
		}
	}
}

// An ERC-20 source's native pays its token leg: the treasury tops up the shortfall against the observed native
// ceiling, and the hold is both legs' ceilings.
func TestAnERC20SweepTopsUpWhatTheSourceLacks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	for _, native := range []int64{0, 1, 10_000_000, 1e15} {
		token := evmHolding(9_000_000, 1_000_000, 0)
		token.Token, token.NativeCeiling = "0x3333333333333333333333333333333333333333", units(native)
		node := &fakeEVMNode{chainID: 11155111, gasPrice: 20, nativeGas: 21_000, tokenGas: 50_000, newHolderGas: 65_000}
		plan, err := PriceERC20(ctx, node, evmNetwork(), token, pricingClock)
		if err != nil || plan.Verdict != VerdictTransfer || plan.Amount.Cmp(units(9_000_000)) != 0 {
			t.Fatalf("native %d: %+v (%v)", native, plan, err)
		}
		transfer := plan.Legs[len(plan.Legs)-1]
		lacks := TopUpShortfall(transfer.MaxFee, units(native))
		total := new(big.Int).Set(transfer.MaxFee)
		if lacks.Sign() > 0 {
			topUp := plan.Legs[0]
			if len(plan.Legs) != 2 || topUp.Kind != LegGasTopUp || topUp.Value.Cmp(lacks) != 0 ||
				topUp.From != token.Treasury || topUp.To != token.Source {
				t.Fatalf("native %d lacks %s for the token leg, yet the legs are %+v", native, lacks, plan.Legs)
			}
			total.Add(total, topUp.MaxFee)
		} else if len(plan.Legs) != 1 {
			t.Fatalf("native %d covers the token leg, yet %d legs were planned", native, len(plan.Legs))
		}
		if transfer.Kind != LegTransfer || transfer.To != token.Token || plan.MaxFee.Cmp(total) != 0 {
			t.Fatalf("native %d: the hold %s is not the legs' %s", native, plan.MaxFee, total)
		}
	}
}
