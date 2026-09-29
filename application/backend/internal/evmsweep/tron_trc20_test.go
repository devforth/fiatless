package evmsweep

import (
	"errors"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/tronoutbound"

	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

const (
	trc20TestContract = "TXYZopYRdj2D9XRtbG411XZZ3kM5VkAeBf"
	trc20TestTreasury = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"
	// The bandwidth price the signing reads, sun per byte.
	tronTestBandwidthSun = int64(1000)
)

func exactFromString(t *testing.T, raw string) ledger.ExactAmount {
	t.Helper()
	amount, err := ledger.ParseExactAmount(raw)
	if err != nil {
		t.Fatalf("parse %q: %v", raw, err)
	}
	return amount
}

// trc20SigningFixture's plan, leg, execution and signer agree; each test breaks exactly one agreement.
func trc20SigningFixture(
	t *testing.T, kind models.EVMSweepERC20PlanLegKind,
) (preparationAuthority, ResolvedTronSourceSigner) {
	t.Helper()
	key, err := crypto.GenerateKey()
	if err != nil {
		t.Fatalf("generate a key: %v", err)
	}
	signer, err := tronoutbound.NewKeySigner(key)
	if err != nil {
		t.Fatalf("build a signer: %v", err)
	}
	resolved, err := NewResolvedTronSourceSigner(
		signer, "local://tron-sweep-source/a/b", "tron-address-v1",
	)
	if err != nil {
		t.Fatalf("wrap the signer: %v", err)
	}

	planID := uuid.New()
	amount := exactFromString(t, "1500000")
	plan := &models.EVMSweepERC20Plan{
		ID:                   planID,
		Outcome:              models.EVMSweepERC20PlanOutcomeTransfer,
		SourceAddress:        trc20TestTreasury,
		TreasuryAddress:      trc20TestTreasury,
		TokenContractAddress: trc20TestContract,
		TokenAmountAtomic:    amount,
	}
	leg := &models.EVMSweepERC20PlanLeg{
		ID: erc20PlanLegID(planID, kind), ERC20PlanID: planID, Kind: kind,
		FeeMode:          models.EVMSweepFeeModeTronResource,
		MaximumFeeAtomic: exactFromString(t, "15000000"),
		ValueAtomic:      exactFromString(t, "0"),
	}

	switch kind {
	case models.EVMSweepERC20PlanLegKindGasTopUp:
		// Gas top-up: treasury -> source in TRX, signed by the treasury.
		plan.TreasuryAddress = signer.Address()
		plan.SourceAddress = trc20TestTreasury
		leg.FromAddress = signer.Address()
		leg.ToAddress = trc20TestTreasury
		leg.ValueAtomic = exactFromString(t, "9000000")
		leg.Calldata = []byte{}
	case models.EVMSweepERC20PlanLegKindTokenTransfer:
		// source -> contract, with the treasury inside the calldata.
		plan.SourceAddress = signer.Address()
		leg.FromAddress = signer.Address()
		leg.ToAddress = trc20TestContract
		data, err := tronTRC20TransferCalldataFor(trc20TestTreasury, amount.Coefficient())
		if err != nil {
			t.Fatalf("encode the transfer: %v", err)
		}
		leg.Calldata = data
	}

	// On a token transfer the leg goes to the contract, but the execution's destination is the treasury.
	destination := leg.ToAddress
	if kind == models.EVMSweepERC20PlanLegKindTokenTransfer {
		destination = plan.TreasuryAddress
	}
	return preparationAuthority{
		Execution: preparationExecutionRow{
			BlockchainID:       uuid.New(),
			SourceAddress:      leg.FromAddress,
			DestinationAddress: destination,
		},
		Evidence: executionPlanEvidence{erc20Plan: plan, erc20Leg: leg},
	}, resolved
}

// Naming the contract as recipient sends the tokens to the contract itself: the call succeeds and the funds are gone.
func TestTRC20TokenLegAddressesTheContractAndPaysTheTreasury(t *testing.T) {
	authority, resolved := trc20SigningFixture(
		t, models.EVMSweepERC20PlanLegKindTokenTransfer,
	)
	reference := tronoutbound.ReferenceBlock{Number: 4242, ID: make([]byte, 32)}

	request, err := tronSweepRequest(authority, resolved, reference, tronTestBandwidthSun, time.Now().UTC())
	if err != nil {
		t.Fatalf("build a TRC-20 token request: %v", err)
	}
	if request.Contract == nil || *request.Contract != trc20TestContract {
		t.Fatalf("contract = %v, want the token contract %q",
			request.Contract, trc20TestContract)
	}
	if request.To != trc20TestTreasury {
		t.Fatalf("recipient = %q, want the treasury %q", request.To, trc20TestTreasury)
	}
	if request.To == trc20TestContract {
		t.Fatal("the token recipient is the contract itself")
	}
	if request.From != authority.Evidence.erc20Leg.FromAddress {
		t.Fatalf("from = %q, want the leg's source", request.From)
	}
	if request.AmountSun == nil || request.AmountSun.Int64() != 1_500_000 {
		t.Fatalf("amount = %v, want the plan's token amount", request.AmountSun)
	}
	// fee_limit caps only energy: the 400-byte bandwidth allowance is burned beside it, within the ceiling.
	if request.FeeLimitSun != 15_000_000-400*tronTestBandwidthSun {
		t.Fatalf("fee limit = %d, want the leg's 15000000 ceiling less its bandwidth", request.FeeLimitSun)
	}
}

func TestTRC20GasTopUpRunsTreasuryToSourceInNativeTRX(t *testing.T) {
	authority, resolved := trc20SigningFixture(
		t, models.EVMSweepERC20PlanLegKindGasTopUp,
	)
	reference := tronoutbound.ReferenceBlock{Number: 7, ID: make([]byte, 32)}

	request, err := tronSweepRequest(authority, resolved, reference, tronTestBandwidthSun, time.Now().UTC())
	if err != nil {
		t.Fatalf("build a gas top-up request: %v", err)
	}
	if request.Contract != nil {
		t.Fatal("a gas top-up carries a contract address")
	}
	if request.From != authority.Evidence.erc20Plan.TreasuryAddress {
		t.Fatalf("from = %q, want the treasury %q",
			request.From, authority.Evidence.erc20Plan.TreasuryAddress)
	}
	if request.To != authority.Evidence.erc20Plan.SourceAddress {
		t.Fatalf("to = %q, want the deposit source %q",
			request.To, authority.Evidence.erc20Plan.SourceAddress)
	}
	if request.From == request.To {
		t.Fatal("the top-up runs from an address to itself")
	}
	if request.AmountSun == nil || request.AmountSun.Int64() != 9_000_000 {
		t.Fatalf("value = %v, want the leg's shortfall 9000000", request.AmountSun)
	}
	// A TRX transfer spends bandwidth, not energy; the schema refuses a non-zero fee limit.
	if request.FeeLimitSun != 0 {
		t.Fatalf("fee limit = %d, want 0 on a native top-up", request.FeeLimitSun)
	}
}

func TestTRC20SigningRefusesEveryDisagreement(t *testing.T) {
	reference := tronoutbound.ReferenceBlock{Number: 1, ID: make([]byte, 32)}
	now := time.Now().UTC()

	// wantText pins the arm where the error names one; otherwise only the sentinel is pinned.
	tests := []struct {
		name     string
		mutate   func(*preparationAuthority)
		want     error
		wantText string
	}{
		{
			name:   "a leg belonging to another plan",
			mutate: func(a *preparationAuthority) { a.Evidence.erc20Leg.ERC20PlanID = uuid.New() },
			want:   ErrExecutionConflict,
		},
		{
			name: "a non-transfer plan",
			mutate: func(a *preparationAuthority) {
				a.Evidence.erc20Plan.Outcome = models.EVMSweepERC20PlanOutcomeZeroBalance
			},
			want:     ErrExecutionConflict,
			wantText: "TRC-20 plan has nothing to sign",
		},
		{
			name: "a leg priced as eip1559",
			mutate: func(a *preparationAuthority) {
				a.Evidence.erc20Leg.FeeMode = models.EVMSweepFeeModeEIP1559
			},
			want:     ErrExecutionConflict,
			wantText: "cannot be signed for Tron",
		},
		{
			// The signer still holds the original source, so the custody check fires first.
			name:   "an execution disagreeing with the leg's source",
			mutate: func(a *preparationAuthority) { a.Execution.SourceAddress = trc20TestContract },
			want:   ErrCustodyIdentity,
		},
		{
			name: "an execution destination that is not the treasury",
			mutate: func(a *preparationAuthority) {
				a.Execution.DestinationAddress = trc20TestContract
			},
			want: ErrExecutionConflict,
		},
		{
			name: "calldata that does not match the plan",
			mutate: func(a *preparationAuthority) {
				a.Evidence.erc20Leg.Calldata = []byte{0x01, 0x02, 0x03}
			},
			want:     ErrExecutionConflict,
			wantText: "calldata does not match its plan",
		},
		{
			name: "a token leg carrying native value",
			mutate: func(a *preparationAuthority) {
				a.Evidence.erc20Leg.ValueAtomic = exactFromString(t, "1")
			},
			want:     ErrExecutionConflict,
			wantText: "token leg carries native value",
		},
		{
			name: "a token leg addressed somewhere other than the contract",
			mutate: func(a *preparationAuthority) {
				a.Evidence.erc20Leg.ToAddress = trc20TestTreasury
				a.Execution.DestinationAddress = trc20TestTreasury
			},
			want: ErrExecutionConflict,
		},
		{
			name: "an unknown leg kind",
			mutate: func(a *preparationAuthority) {
				a.Evidence.erc20Leg.Kind = models.EVMSweepERC20PlanLegKind("wire_transfer")
			},
			want:     ErrExecutionConflict,
			wantText: `unsupported TRC-20 sweep leg kind "wire_transfer"`,
		},
		{
			name:     "no leg at all",
			mutate:   func(a *preparationAuthority) { a.Evidence.erc20Leg = nil },
			want:     ErrExecutionConflict,
			wantText: "has no plan or no leg evidence",
		},
	}
	for _, test := range tests {
		authority, resolved := trc20SigningFixture(
			t, models.EVMSweepERC20PlanLegKindTokenTransfer,
		)
		test.mutate(&authority)
		_, err := tronSweepRequest(authority, resolved, reference, tronTestBandwidthSun, now)
		if err == nil || !errors.Is(err, test.want) ||
			(test.wantText != "" && !strings.Contains(err.Error(), test.wantText)) {
			t.Fatalf("%s: err = %v, want %v %q", test.name, err, test.want, test.wantText)
		}
	}

	// A foreign signer, checked separately because it must name the custody error.
	authority, resolved := trc20SigningFixture(
		t, models.EVMSweepERC20PlanLegKindTokenTransfer,
	)
	authority.Execution.SourceAddress = trc20TestTreasury
	authority.Evidence.erc20Leg.FromAddress = trc20TestTreasury
	if _, err := tronSweepRequest(
		authority, resolved, reference, tronTestBandwidthSun, now,
	); !errors.Is(err, ErrCustodyIdentity) {
		t.Fatalf("a foreign signer gave %v, want ErrCustodyIdentity", err)
	}

	topUp, topUpSigner := trc20SigningFixture(
		t, models.EVMSweepERC20PlanLegKindGasTopUp,
	)
	topUp.Evidence.erc20Leg.ValueAtomic = exactFromString(t, "0")
	_, err := tronSweepRequest(topUp, topUpSigner, reference, tronTestBandwidthSun, now)
	if err == nil || !errors.Is(err, ErrExecutionConflict) ||
		!strings.Contains(err.Error(), "a gas top-up leg carries no value") {
		t.Fatalf("a zero-value gas top-up gave %v, want the no-value conflict", err)
	}
}

// The schema's tron_resource arm needs every EVM fee field zero, and refuses at INSERT after the node round trip.
func TestTronTRC20LegShapeMatchesTheSchema(t *testing.T) {
	planID := uuid.New()
	leg := buildTronTRC20PlanLeg(
		planID, uuid.New(), 1,
		models.EVMSweepERC20PlanLegKindTokenTransfer, nil,
		trc20TestTreasury, trc20TestContract,
		new(big.Int), []byte{0xa9, 0x05, 0x9c, 0xbb},
		"0x"+"ab"+"cd"+"ef"+"01"+"23"+"45"+"67"+"89"+
			"abcdef0123456789abcdef0123456789abcdef0123456789", 99,
		"tron-sweep-grpc", 15_000_000,
	)
	if leg.FeeMode != models.EVMSweepFeeModeTronResource {
		t.Fatalf("fee mode = %s, want tron_resource", leg.FeeMode)
	}
	if leg.GasLimit != 0 {
		t.Fatalf("gas limit = %d, want 0 on a chain with no gas", leg.GasLimit)
	}
	for name, value := range map[string]ledger.ExactAmount{
		"base fee":       leg.FeeObservedBaseFeeAtomic,
		"legacy price":   leg.LegacyGasPriceAtomic,
		"priority fee":   leg.MaxPriorityFeeAtomic,
		"max fee de gas": leg.MaxFeePerGasAtomic,
	} {
		if !value.IsZero() {
			t.Fatalf("%s = %s, want zero", name, value)
		}
	}
	if leg.MaximumFeeAtomic.Coefficient().Int64() != 15_000_000 {
		t.Fatalf("ceiling = %s, want 15000000", leg.MaximumFeeAtomic)
	}
	if leg.ID != erc20PlanLegID(planID, models.EVMSweepERC20PlanLegKindTokenTransfer) {
		t.Fatal("the leg id is not derived from its plan and kind")
	}
	topUpID := erc20PlanLegID(planID, models.EVMSweepERC20PlanLegKindGasTopUp)
	if leg.ID == topUpID {
		t.Fatal("both leg kinds derive the same id")
	}
}

// A wrong prefix matches no item, which looks exactly like an idle lane.
func TestTokenAssetKeyFollowsTheFamily(t *testing.T) {
	if got := TronProfile.tokenAssetKey(trc20TestContract); got != "tron:trc20:"+trc20TestContract {
		t.Fatalf("Tron token asset key = %q", got)
	}
	// EVM folds its address; Tron must not, since base58check is case-significant.
	mixed := "0x52908400098527886E0F7030069857D2E4169EE7"
	if got := EIP155Profile.tokenAssetKey(mixed); got != "evm:erc20:"+
		"0x52908400098527886e0f7030069857d2e4169ee7" {
		t.Fatalf("EVM token asset key = %q, want the folded form", got)
	}
	if TronProfile.tokenAssetKey(trc20TestContract) ==
		EIP155Profile.tokenAssetKey(trc20TestContract) {
		t.Fatal("two families derived the same token asset key")
	}
}

// Off EIP-155 the only valid fence is 0; the schema refuses any other value at INSERT.
func TestReplayFenceValidityIsPerFamily(t *testing.T) {
	if !validReplayFenceForProfile(EIP155Profile, 56) {
		t.Fatal("a real EVM chain id was rejected")
	}
	if validReplayFenceForProfile(EIP155Profile, 0) {
		t.Fatal("an absent fence was accepted on EIP-155")
	}
	if !validReplayFenceForProfile(TronProfile, 0) {
		t.Fatal("Tron's absent fence was rejected")
	}
	if validReplayFenceForProfile(TronProfile, 56) {
		t.Fatal("an EIP-155 fence was accepted on Tron")
	}
}

// A deposit that needs a top-up never held TRX, so it is unactivated and the sender pays account creation.
func TestGasTopUpPricesAccountActivation(t *testing.T) {
	prices := TronFeePrices{
		BandwidthPerByte:   1000,
		EnergyPerUnit:      420,
		AccountCreationSun: 1_000_000,
	}

	plain, err := tronMaximumFeeSun(TronNativeTransferRequirement(), prices)
	if err != nil {
		t.Fatalf("price a plain transfer: %v", err)
	}
	activating, err := tronMaximumFeeSun(
		TronAccountActivatingTransferRequirement(), prices,
	)
	if err != nil {
		t.Fatalf("price an activating transfer: %v", err)
	}
	if activating <= plain {
		t.Fatalf("an activating transfer costs %d, not more than a plain %d",
			activating, plain)
	}
	if activating-plain != prices.AccountCreationSun {
		t.Fatalf("activation cost %d, want the chain parameter %d",
			activating-plain, prices.AccountCreationSun)
	}
	free := prices
	free.AccountCreationSun = 0
	zeroCost, err := tronMaximumFeeSun(
		TronAccountActivatingTransferRequirement(), free,
	)
	if err != nil {
		t.Fatalf("price against a zero activation fee: %v", err)
	}
	if zeroCost != plain {
		t.Fatalf("zero activation fee changed the ceiling: %d vs %d", zeroCost, plain)
	}
	// A negative parameter is a node answering nonsense, not a discount.
	broken := prices
	broken.AccountCreationSun = -1
	if _, err := tronMaximumFeeSun(
		TronAccountActivatingTransferRequirement(), broken,
	); err == nil {
		t.Fatal("a negative activation fee was accepted")
	}
	// The fee model is part of the policy digest, so this change must show in it.
	if !strings.Contains(
		tronFeePolicyDigestInput(320, 400), "top_up_assumes_account_activation=true",
	) {
		t.Fatal("the fee policy digest does not cover the activation assumption")
	}
	if !strings.Contains(tronFeePolicyDigestInput(320, 400), "v3") {
		t.Fatal("the fee policy version was not bumped for the new derivation")
	}
}

// A TRC-20 may return false instead of reverting (e.g. a blacklisted holder); such a transfer moves nothing.
func TestTRC20TransferReturningFalseIsRefused(t *testing.T) {
	falseWord := make([]byte, 32)
	if err := requireTronTRC20True([][]byte{falseWord}); err == nil {
		t.Fatal("a transfer returning false was accepted as viable")
	}

	trueWord := make([]byte, 32)
	trueWord[31] = 1
	if err := requireTronTRC20True([][]byte{trueWord}); err != nil {
		t.Fatalf("a transfer returning true was refused: %v", err)
	}
	// USDT's transfer returns nothing; refusing an empty result would make it unsweepable.
	for name, result := range map[string][][]byte{
		"no result at all": nil,
		"an empty word":    {{}},
	} {
		if err := requireTronTRC20True(result); err != nil {
			t.Fatalf("%s was refused: %v", name, err)
		}
	}
	if err := requireTronTRC20True([][]byte{{0x01}}); err == nil {
		t.Fatal("a malformed return word was accepted")
	}
}
