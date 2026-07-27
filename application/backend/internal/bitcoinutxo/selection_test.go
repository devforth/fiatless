package bitcoinutxo

import (
	"bytes"
	"errors"
	"testing"

	"fiatless/pkg/blockchains/bitcoin/txsize"

	"github.com/google/uuid"
)

// p2wpkhScript builds a real 22-byte P2WPKH scriptPubKey: OP_0 <20-byte hash>.
// Real scripts matter here because every size and dust figure is derived from
// script CLASSIFICATION -- a synthetic byte blob would fall through to the
// conservative legacy branch and quietly test different arithmetic than
// production runs.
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

// TestTheSelectionAlwaysBalances is the identity the whole lane rests on. Any
// shortfall between inputs and outputs is paid to a miner with no record of why,
// so it is asserted on every shape of selection rather than on one.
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

// TestFundsThatCoverTheTargetButNotTheFeeAreRefused is the test this selector
// exists to pass.
//
// A selector that compares inputs against the TARGET alone reports success here
// and hands back a transaction whose fee is negative -- or, worse, one that
// silently pays the recipient less so the arithmetic closes. Both are broken
// payments. The correct outcome is a refusal the caller can act on.
func TestFundsThatCoverTheTargetButNotTheFeeAreRefused(t *testing.T) {
	// One coin worth exactly the target: there is nothing left for a fee.
	request := baseRequest([]Candidate{candidate(100_000, 0)}, 100_000, 10)

	_, err := Select(request)
	if !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("expected insufficient funds, got %v", err)
	}
}

// TestChangeBelowDustBecomesFee pins the case that is easy to get subtly wrong.
//
// When the leftover is too small to be a relayable output, Bitcoin cannot express
// it at all and it goes to the miner. The reported fee must then be the WHOLE
// remainder, not the fee estimate -- if it were the estimate, the reservation's
// totals would disagree with the transaction the signer goes on to build, and the
// difference would be unaccounted.
func TestChangeBelowDustBecomesFee(t *testing.T) {
	changeScript := p2wpkhScript(0x33)
	recipientScript := p2wpkhScript(0x22)
	dust := txsize.DustLimit(changeScript)

	// Size the coin so that after the target and the two-output fee, the leftover
	// lands just under the dust limit.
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

// TestChangeAtOrAboveDustIsAnOutput is the other side of the boundary. Without
// it, a selector that always dropped change would pass the test above.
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

// TestLargestFirstMinimisesInputs guards the ordering. Fed small-to-large, a
// selector that honoured the caller's order would take three coins where one
// does -- and the customer pays for the two extra inputs.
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

// TestARepeatedOutpointIsRefused. One outpoint is one coin; migration 41's unique
// index guarantees it in the database, so a repeat here means the caller built its
// candidate list wrongly. Summing it twice would produce a reservation that
// believes it holds value it does not -- exactly the failure the lane prevents.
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

// TestTheFeeScalesWithTheRate. A selector that ignored the rate would pass every
// balance assertion above while building transactions nobody will relay.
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

// TestAZeroFeeRateIsRefused. It would look like a successful selection right up
// until the send silently never propagated.
func TestAZeroFeeRateIsRefused(t *testing.T) {
	for _, rate := range []int64{0, -1} {
		if _, err := Select(baseRequest(
			[]Candidate{candidate(1_000_000, 0)}, 100_000, rate)); err == nil {
			t.Fatalf("fee rate %d must be refused", rate)
		}
	}
}

// TestTooManyInputsIsRefusedRatherThanBuilt. A wallet of dust funding a large
// payment must produce a legible operator signal, not a transaction that exceeds
// the standardness limit and is quietly never relayed.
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

// TestAPaymentBelowTheRecipientDustLimitIsRefusedBeforeAnythingIsReserved.
//
// The change output was already checked against the dust limit; the payment
// itself was not. A dust payment is not a slow transaction, it is one every node
// refuses to relay — and on Bitcoin that refusal is a trap: the withdrawal
// requeues onto the same coins (migration 42 forbids releasing a signed
// reservation), rebuilds the identical dust output, and burns its attempts while
// the coins stay held with no way back.
//
// It must NOT be ErrInsufficientFunds. The worker treats that as "wait", and no
// amount of waiting makes 100 sat relayable.
func TestAPaymentBelowTheRecipientDustLimitIsRefusedBeforeAnythingIsReserved(t *testing.T) {
	dust := txsize.DustLimit(p2wpkhScript(0x22))

	_, err := Select(baseRequest([]Candidate{candidate(1_000_000, 0)}, dust-1, 10))
	if !errors.Is(err, ErrDustPayment) {
		t.Fatalf("a %d sat payment must be refused as dust, got %v", dust-1, err)
	}
	if errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("dust is unpayable, not a funding shortfall the caller should wait on: %v", err)
	}

	// The boundary is inclusive, so a selector that simply refused small payments
	// would not pass: exactly the dust limit is a legal output.
	if _, err := Select(baseRequest(
		[]Candidate{candidate(1_000_000, 0)}, dust, 10)); err != nil {
		t.Fatalf("a payment of exactly the %d sat dust limit is relayable: %v", dust, err)
	}
}

// TestAnEmptyWalletReportsInsufficientFunds rather than a nil selection that a
// caller might read as "reserved nothing, successfully".
func TestAnEmptyWalletReportsInsufficientFunds(t *testing.T) {
	if _, err := Select(baseRequest(nil, 100_000, 10)); !errors.Is(err, ErrInsufficientFunds) {
		t.Fatalf("expected insufficient funds, got %v", err)
	}
}
