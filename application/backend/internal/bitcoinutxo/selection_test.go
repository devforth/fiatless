package bitcoinutxo

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"fiatless/pkg/blockchains/bitcoin/txsize"

	"github.com/google/uuid"
)

// Real scripts: size and dust figures depend on script classification.
func p2wpkhScript(seed byte) []byte {
	script := make([]byte, 22)
	script[0], script[1] = 0x00, 0x14
	for i := 2; i < 22; i++ {
		script[i] = seed
	}
	return script
}

func candidate(amountSat int64, vout uint32) Candidate {
	return Candidate{
		ID:           uuid.New(),
		TxID:         "0x" + repeat("ab", 32),
		Vout:         vout,
		Address:      "bc1qexample",
		ScriptPubKey: p2wpkhScript(0x11),
		AmountSat:    amountSat,
	}
}

func repeat(unit string, times int) string {
	var out bytes.Buffer
	for i := 0; i < times; i++ {
		out.WriteString(unit)
	}
	return out.String()
}

func baseRequest(candidates []Candidate, targetSat, feeRate int64) SelectionRequest {
	return SelectionRequest{
		Candidates:         candidates,
		TargetSat:          targetSat,
		RecipientScript:    p2wpkhScript(0x22),
		ChangeScript:       p2wpkhScript(0x33),
		FeeRateSatPerVByte: feeRate,
	}
}

func TestTheSelectionAlwaysBalances(t *testing.T) {
	for name, request := range map[string]SelectionRequest{
		"one large coin, change": baseRequest(
			[]Candidate{candidate(1_000_000, 0)}, 400_000, 10),
		"several coins": baseRequest([]Candidate{
			candidate(30_000, 0), candidate(50_000, 1), candidate(40_000, 2),
		}, 100_000, 5),
		"high fee rate": baseRequest(
			[]Candidate{candidate(5_000_000, 0)}, 1_000_000, 300),
	} {
		t.Run(name, func(t *testing.T) {
			selection, err := Select(request)
			if err != nil {
				t.Fatalf("select: %v", err)
			}
			if selection.InputSat != request.TargetSat+selection.FeeSat+selection.ChangeSat {
				t.Fatalf("selection does not balance: %d in, %d target + %d fee + %d change",
					selection.InputSat, request.TargetSat, selection.FeeSat, selection.ChangeSat)
			}
			if selection.FeeSat <= 0 {
				t.Fatalf("a transaction must pay a fee, got %d", selection.FeeSat)
			}
		})
	}
}

func TestFundsThatCoverTheTargetButNotTheFeeAreRefused(t *testing.T) {
	request := baseRequest([]Candidate{candidate(100_000, 0)}, 100_000, 10)

	_, err := Select(request)
	if !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("expected insufficient funds, got %v", err)
	}
}

func TestChangeBelowDustBecomesFee(t *testing.T) {
	changeScript := p2wpkhScript(0x33)
	recipientScript := p2wpkhScript(0x22)
	dust := txsize.DustLimit(changeScript)

	// The leftover lands just under the dust limit after the target and two-output fee.
	feeRate := int64(10)
	inputScripts := [][]byte{p2wpkhScript(0x11)}
	feeWithChange := feeRate * int64(txsize.TransactionVBytes(
		inputScripts, [][]byte{recipientScript, changeScript}))
	target := int64(500_000)
	amount := target + feeWithChange + dust - 1

	selection, err := Select(baseRequest([]Candidate{candidate(amount, 0)}, target, feeRate))
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if selection.HasChange() {
		t.Fatalf("change of %d sat is below the %d sat dust limit and must not be an output",
			selection.ChangeSat, dust)
	}
	if selection.FeeSat != amount-target {
		t.Fatalf("the whole remainder must go to fee: got %d, want %d",
			selection.FeeSat, amount-target)
	}
	if selection.InputSat != target+selection.FeeSat {
		t.Fatalf("selection does not balance without change")
	}
}

func TestChangeAtOrAboveDustIsAnOutput(t *testing.T) {
	selection, err := Select(baseRequest(
		[]Candidate{candidate(2_000_000, 0)}, 500_000, 10))
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if !selection.HasChange() {
		t.Fatal("a 1.5 million sat remainder is change, not fee")
	}
	if selection.ChangeSat < txsize.DustLimit(p2wpkhScript(0x33)) {
		t.Fatalf("change %d is below the dust limit", selection.ChangeSat)
	}
}

func TestLargestFirstMinimisesInputs(t *testing.T) {
	selection, err := Select(baseRequest([]Candidate{
		candidate(10_000, 0), candidate(20_000, 1), candidate(900_000, 2),
	}, 500_000, 10))
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if len(selection.Coins) != 1 {
		t.Fatalf("expected the single large coin, got %d coins", len(selection.Coins))
	}
	if selection.Coins[0].AmountSat != 900_000 {
		t.Fatalf("expected the 900000 sat coin, got %d", selection.Coins[0].AmountSat)
	}
}

func TestARepeatedOutpointIsRefused(t *testing.T) {
	coin := candidate(1_000_000, 0)
	_, err := Select(baseRequest([]Candidate{coin, coin}, 100_000, 10))
	if err == nil {
		t.Fatal("a repeated outpoint must be refused")
	}
	if errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("a repeated outpoint is a caller bug, not a funding shortfall: %v", err)
	}
}

func TestTheFeeScalesWithTheRate(t *testing.T) {
	cheap, err := Select(baseRequest([]Candidate{candidate(5_000_000, 0)}, 1_000_000, 1))
	if err != nil {
		t.Fatalf("select at 1 sat/vB: %v", err)
	}
	expensive, err := Select(baseRequest([]Candidate{candidate(5_000_000, 0)}, 1_000_000, 50))
	if err != nil {
		t.Fatalf("select at 50 sat/vB: %v", err)
	}
	if expensive.FeeSat != cheap.FeeSat*50 {
		t.Fatalf("fee must scale linearly with the rate: %d at 1 sat/vB, %d at 50",
			cheap.FeeSat, expensive.FeeSat)
	}
}

func TestAZeroFeeRateIsRefused(t *testing.T) {
	for _, rate := range []int64{0, -1} {
		// Not ErrInsufficientFunds: the worker waits on that, parking every withdrawal forever.
		_, err := Select(baseRequest([]Candidate{candidate(1_000_000, 0)}, 100_000, rate))
		if err == nil || !strings.Contains(err.Error(), "bitcoin selection requires a positive fee rate") ||
			errors.Is(err, ErrInsufficientFunds) {
			t.Fatalf("fee rate %d: err = %v, want the positive-fee-rate refusal", rate, err)
		}
	}
}

func TestTooManyInputsIsRefusedRatherThanBuilt(t *testing.T) {
	candidates := make([]Candidate, 0, maxSelectedInputs+10)
	for i := 0; i < maxSelectedInputs+10; i++ {
		candidates = append(candidates, candidate(1_000, uint32(i)))
	}
	_, err := Select(baseRequest(candidates, 10_000_000, 10))
	if !errors.Is(err, ErrTooManyInputs) {
		t.Fatalf("expected ErrTooManyInputs, got %v", err)
	}
}

// Not ErrInsufficientFunds: the worker waits on that, and no wait makes dust relayable.
func TestAPaymentBelowTheRecipientDustLimitIsRefusedBeforeAnythingIsReserved(t *testing.T) {
	dust := txsize.DustLimit(p2wpkhScript(0x22))

	_, err := Select(baseRequest([]Candidate{candidate(1_000_000, 0)}, dust-1, 10))
	if !errors.Is(err, ErrDustPayment) {
		t.Fatalf("a %d sat payment must be refused as dust, got %v", dust-1, err)
	}
	if errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("dust is unpayable, not a funding shortfall the caller should wait on: %v", err)
	}

	// Inclusive boundary: without it a selector refusing all small payments would pass.
	if _, err := Select(baseRequest(
		[]Candidate{candidate(1_000_000, 0)}, dust, 10)); err != nil {
		t.Fatalf("a payment of exactly the %d sat dust limit is relayable: %v", dust, err)
	}
}

func TestAnEmptyWalletReportsInsufficientFunds(t *testing.T) {
	if _, err := Select(baseRequest(nil, 100_000, 10)); !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("expected insufficient funds, got %v", err)
	}
}

// BIP-49 P2SH-P2WPKH: OP_HASH160 <20-byte hash> OP_EQUAL.
func p2shScript(seed byte) []byte {
	script := make([]byte, 23)
	script[0], script[1] = 0xa9, 0x14
	for i := 2; i < 22; i++ {
		script[i] = seed
	}
	script[22] = 0x87
	return script
}

// Every other test spends native segwit, so only this one catches pricing every input as P2WPKH.
func TestAWrappedSegwitWalletIsPricedAsWrapped(t *testing.T) {
	const feeRate, target = int64(10), int64(500_000)
	changeScript := p2shScript(0x33)
	request := SelectionRequest{
		Candidates: []Candidate{{
			ID: uuid.New(), TxID: "0x" + repeat("ab", 32), Vout: 0,
			Address: "2NwrapPed", ScriptPubKey: p2shScript(0x11), AmountSat: 2_000_000,
		}},
		TargetSat:          target,
		RecipientScript:    p2wpkhScript(0x22),
		ChangeScript:       changeScript,
		FeeRateSatPerVByte: feeRate,
	}
	selection, err := Select(request)
	if err != nil {
		t.Fatalf("select: %v", err)
	}
	if selection.InputSat != selection.FeeSat+selection.ChangeSat+target {
		t.Fatalf("selection does not balance: %d in, %d fee + %d change + %d target",
			selection.InputSat, selection.FeeSat, selection.ChangeSat, target)
	}
	wantFee := feeRate * int64(txsize.TransactionVBytes(
		[][]byte{request.Candidates[0].ScriptPubKey},
		[][]byte{request.RecipientScript, changeScript}))
	if selection.FeeSat != wantFee {
		t.Fatalf("fee = %d, want %d", selection.FeeSat, wantFee)
	}
	// A misclassified input prices at native 68 vB instead of 91, exactly 23*feeRate low.
	nativeFee := feeRate * int64(txsize.TransactionVBytes(
		[][]byte{p2wpkhScript(0x11)},
		[][]byte{request.RecipientScript, changeScript}))
	if selection.FeeSat-nativeFee != 23*feeRate {
		t.Fatalf("a wrapped input cost %d more than a native one, want %d",
			selection.FeeSat-nativeFee, 23*feeRate)
	}

	dust := txsize.DustLimit(changeScript)
	if dust != 540 {
		t.Fatalf("P2SH change dust limit is %d, Core's is 540", dust)
	}
	request.Candidates[0].AmountSat = target + wantFee + dust - 1
	belowDust, err := Select(request)
	if err != nil {
		t.Fatalf("select with sub-dust change: %v", err)
	}
	if belowDust.HasChange() {
		t.Fatalf("change of %d sat is below the %d sat P2SH dust limit and must "+
			"go to fee rather than become an unrelayable output",
			belowDust.ChangeSat, dust)
	}
	request.Candidates[0].AmountSat = target + wantFee + dust
	atDust, err := Select(request)
	if err != nil {
		t.Fatalf("select with change exactly at dust: %v", err)
	}
	// Inclusive boundary: without it a selector that always dropped change would pass.
	if atDust.ChangeSat != dust {
		t.Fatalf("change exactly at the dust limit must be an output of %d, got %d",
			dust, atDust.ChangeSat)
	}
}
