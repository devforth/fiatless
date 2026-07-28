package xrpl

import (
	"strconv"
	"strings"
	"testing"

	"fiatless/internal/chainsync/scan"

	"github.com/google/uuid"
)

// A second issuer, so every test below can tell "USD" apart from "USD".
var otherIssuerAddress = mustTestAddress(0x04)

// issuedDecoder binds the native asset and both issuers' USD to DIFFERENT chain
// assets, which is the only arrangement in which a code-keyed bug is visible.
func issuedDecoder(t *testing.T) (decoder *Decoder, native, alphaUSD, betaUSD uuid.UUID) {
	t.Helper()
	native, alphaUSD, betaUSD = uuid.New(), uuid.New(), uuid.New()
	decoder, err := NewDecoder(
		Asset{ChainAssetID: native},
		IssuedAsset{Currency: "USD", Issuer: issuerAddress, ChainAssetID: alphaUSD},
		IssuedAsset{Currency: "USD", Issuer: otherIssuerAddress, ChainAssetID: betaUSD},
	)
	if err != nil {
		t.Fatalf("new XRPL decoder: %v", err)
	}
	return decoder, native, alphaUSD, betaUSD
}

// rippleState builds one trust-line node. currency is the WIRE spelling, so a
// test can hand it the hex form rippled uses for a non-standard code.
func rippleState(currency, low, high, previous, final string) AffectedNode {
	node := AffectedNode{
		EntryType:     EntryTypeRippleState,
		LowAccount:    low,
		HighAccount:   high,
		IssuedBalance: &IssuedAmount{Currency: currency, Value: final},
	}
	if previous == "" {
		node.Created = true
		return node
	}
	node.PreviousIssuedBalance = &IssuedAmount{Currency: currency, Value: previous}
	return node
}

// issuedPayment wraps one or more trust-line nodes in a transaction whose payer
// also moved XRP, because the fee debit is required on every XRPL transaction.
func issuedPayment(nodes ...AffectedNode) Observation {
	destination := recipientAddress
	return Observation{
		TxHash: testHash(7), LedgerHash: testHash(8), LedgerIndex: 90_000_100,
		TransactionIndex: 1, Account: senderAddress, Destination: &destination,
		TransactionType: "Payment", FeeDrops: "12", TransactionResult: ResultSuccess,
		AffectedNodes: append(
			[]AffectedNode{accountRoot(senderAddress, "100000000", "99999988")},
			nodes...),
	}
}

// decodedEffects flattens the single balance-change event the XRPL decoder
// emits. There is exactly one, or none for a transaction that moved nothing.
func decodedEffects(decoded scan.DecodedTransaction) []scan.Effect {
	var effects []scan.Effect
	for _, event := range decoded.Events {
		effects = append(effects, event.Effects...)
	}
	return effects
}

func issuedEffects(t *testing.T, decoder *Decoder, native uuid.UUID, observation Observation) []scan.Effect {
	t.Helper()
	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	issued := make([]scan.Effect, 0, len(decodedEffects(decoded)))
	for _, effect := range decodedEffects(decoded) {
		if effect.ChainAssetID != native {
			issued = append(issued, effect)
		}
	}
	return issued
}

// TestIssuedCurrencyIsKeyedByThePairNotTheCode.
//
// Two issuers' USD are two assets. The two lines in this one transaction move
// DIFFERENT amounts on purpose: a decoder that keyed on the code alone would
// still produce two effects, and only the asset ids and the amounts tell the
// right answer from the wrong one.
func TestIssuedCurrencyIsKeyedByThePairNotTheCode(t *testing.T) {
	decoder, native, alphaUSD, betaUSD := issuedDecoder(t)

	effects := issuedEffects(t, decoder, native, issuedPayment(
		// Alpha issues; the sender holds. Low is the holder, so the delta is read
		// as written: +3.25.
		rippleState("USD", senderAddress, issuerAddress, "2.25", "5.5"),
		// Beta issues and is the LOW side, so its balance is the negative of what
		// the holder has. -1 to -8 is the recipient being credited 7.
		rippleState("USD", otherIssuerAddress, recipientAddress, "-1", "-8"),
	))
	if len(effects) != 2 {
		t.Fatalf("want two trust-line effects, got %d: %#v", len(effects), effects)
	}

	byAsset := map[uuid.UUID]scan.Effect{}
	for _, effect := range effects {
		byAsset[effect.ChainAssetID] = effect
	}
	alpha, ok := byAsset[alphaUSD]
	if !ok {
		t.Fatalf("no effect for the issuer %s USD; effects: %#v", issuerAddress, effects)
	}
	if alpha.Address != senderAddress || alpha.RawAmount != "3.25" {
		t.Fatalf("alpha USD credited %s with %s, want %s with 3.25",
			alpha.Address, alpha.RawAmount, senderAddress)
	}
	beta, ok := byAsset[betaUSD]
	if !ok {
		t.Fatalf("no effect for the issuer %s USD; effects: %#v", otherIssuerAddress, effects)
	}
	if beta.Address != recipientAddress || beta.RawAmount != "7" {
		t.Fatalf("beta USD credited %s with %s, want %s with 7 — an issuer's balance "+
			"going more negative is its holder being credited",
			beta.Address, beta.RawAmount, recipientAddress)
	}
	if alpha.EffectKey == beta.EffectKey {
		t.Fatal("two issuers' USD share one effect key")
	}
	if !strings.Contains(alpha.EffectKey, issuerAddress) {
		t.Fatalf("effect key %q does not name the issuer it belongs to", alpha.EffectKey)
	}
}

// TestIssuedAmountKeepsDigitsFloat64Loses.
//
// 9999999999999999 is a legal issued amount — sixteen significant digits is
// exactly the protocol's mantissa width — and it is NOT a float64. This is the
// property that separates an XRPL IOU from every other asset here, where an
// amount is an integer scaled by fixed decimals.
func TestIssuedAmountKeepsDigitsFloat64Loses(t *testing.T) {
	const exact = "9999999999999999"

	// The fixture is a real trap, not a round number that survives anything.
	rounded, err := strconv.ParseFloat(exact, 64)
	if err != nil {
		t.Fatal(err)
	}
	if strconv.FormatFloat(rounded, 'f', -1, 64) == exact {
		t.Fatalf("fixture %s survives float64; it would prove nothing", exact)
	}

	decoder, native, alphaUSD, _ := issuedDecoder(t)
	effects := issuedEffects(t, decoder, native, issuedPayment(
		rippleState("USD", senderAddress, issuerAddress, "", exact)))
	if len(effects) != 1 {
		t.Fatalf("want one trust-line effect, got %d", len(effects))
	}
	if effects[0].RawAmount != exact || effects[0].Amount.String() != exact {
		t.Fatalf("amount = %s / %s, want %s — a float64 anywhere on this path "+
			"rounds somebody's balance", effects[0].RawAmount, effects[0].Amount.String(), exact)
	}
	if effects[0].ChainAssetID != alphaUSD {
		t.Fatalf("credited %v, want %v", effects[0].ChainAssetID, alphaUSD)
	}
}

// TestIssuedAmountBeyondTheMantissaIsRefused. Seventeen significant digits is
// not an amount the ledger can hold, so a node reporting one is reporting
// something that cannot be true, and rounding it into range would invent money.
func TestIssuedAmountBeyondTheMantissaIsRefused(t *testing.T) {
	decoder, _, _, _ := issuedDecoder(t)
	_, err := decoder.Decode(issuedPayment(
		rippleState("USD", senderAddress, issuerAddress, "", "1234567890123456.7")))
	if err == nil || !strings.Contains(err.Error(), "significant digits") {
		t.Fatalf("a 17-digit issued amount must be refused, got %v", err)
	}
}

// TestHexCurrencySpellingKeysTheSameAsset.
//
// rippled writes a standard code as three characters and may write the same
// currency as its 160-bit hex form. Two keys for one asset means a payment
// arriving under the unmapped spelling is silently ignored — a deposit that
// happened on chain and never reached the ledger.
func TestHexCurrencySpellingKeysTheSameAsset(t *testing.T) {
	decoder, native, alphaUSD, _ := issuedDecoder(t)
	// 0x00, eleven zero bytes, "USD", five zero bytes.
	const hexUSD = "0000000000000000000000005553440000000000"

	effects := issuedEffects(t, decoder, native, issuedPayment(
		rippleState(hexUSD, senderAddress, issuerAddress, "1", "4")))
	if len(effects) != 1 || effects[0].ChainAssetID != alphaUSD {
		t.Fatalf("the hex spelling of USD must key the same asset, got %#v", effects)
	}
	if effects[0].EffectKey != "trustline:xrpl:USD:"+issuerAddress+":"+senderAddress {
		t.Fatalf("effect key %q is not the canonical spelling", effects[0].EffectKey)
	}
}

// TestStrangersTrustLinesCannotHaltTheChain.
//
// Every ledger carries other people's trust lines, and a 160-bit currency code
// is opaque: anyone can create one this deployment's canonical spelling rejects.
// If that refused the observation, one stranger's TrustSet would stop XRPL
// ingestion for every deposit on the network.
func TestStrangersTrustLinesCannotHaltTheChain(t *testing.T) {
	decoder, native, _, _ := issuedDecoder(t)

	for name, currency := range map[string]string{
		// A reserved encoding: leading zero byte, non-zero outside the code slot.
		"reserved encoding": "0000000000000001000000005553440000000000",
		// The hex form of XRP, which is not an issued currency at all.
		"hex XRP": "0000000000000000000000005852500000000000",
		// A code of a length the protocol does not use.
		"wrong length": "USDT",
	} {
		t.Run(name, func(t *testing.T) {
			decoded, err := decoder.Decode(issuedPayment(
				rippleState(currency, senderAddress, issuerAddress, "1", "4")))
			if err != nil {
				t.Fatalf("a stranger's trust line must be skipped, not halt the chain: %v", err)
			}
			for _, effect := range decodedEffects(decoded) {
				if effect.ChainAssetID != native {
					t.Fatalf("a currency this deployment cannot key produced an effect: %#v", effect)
				}
			}
		})
	}
}

// TestUnlistedIssuerIsNotDecoded. An issuer nobody approved is somebody else's
// money moving through the same ledgers.
func TestUnlistedIssuerIsNotDecoded(t *testing.T) {
	decoder, native, _, _ := issuedDecoder(t)
	stranger := mustTestAddress(0x09)

	decoded, err := decoder.Decode(issuedPayment(
		rippleState("USD", senderAddress, stranger, "1", "4")))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	for _, effect := range decodedEffects(decoded) {
		if effect.ChainAssetID != native {
			t.Fatalf("an unlisted issuer's USD was credited: %#v", effect)
		}
	}
}

// TestUnchangedTrustLineEmitsNothing. rippled lists an entry a transaction
// touched even when the balance did not move; posting a zero delta would create
// an effect for money that did not go anywhere.
func TestUnchangedTrustLineEmitsNothing(t *testing.T) {
	decoder, native, _, _ := issuedDecoder(t)

	unchanged := AffectedNode{
		EntryType:     EntryTypeRippleState,
		LowAccount:    senderAddress,
		HighAccount:   issuerAddress,
		IssuedBalance: &IssuedAmount{Currency: "USD", Value: "5"},
	}
	if effects := issuedEffects(t, decoder, native, issuedPayment(unchanged)); len(effects) != 0 {
		t.Fatalf("an untouched balance produced %#v", effects)
	}
}

// TestNativeOnlyDecoderIgnoresEveryTrustLine proves the old behaviour is intact
// for a deployment that has admitted no issued currency, which is most of them.
func TestNativeOnlyDecoderIgnoresEveryTrustLine(t *testing.T) {
	decoder, native := testDecoder(t)

	decoded, err := decoder.Decode(issuedPayment(
		rippleState("USD", senderAddress, issuerAddress, "1", "4")))
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(decodedEffects(decoded)) != 1 || decodedEffects(decoded)[0].ChainAssetID != native {
		t.Fatalf("a native-only decoder emitted %#v", decodedEffects(decoded))
	}
	if decoder.IssuedAssetIDs() != nil {
		t.Fatal("a native-only decoder claims issued bindings")
	}
}

// TestDecoderRefusesTwoBindingsForOnePair. One (currency, issuer) is one asset;
// two chain asset ids for it would make which one a deposit credits depend on
// map iteration order.
func TestDecoderRefusesTwoBindingsForOnePair(t *testing.T) {
	_, err := NewDecoder(
		Asset{ChainAssetID: uuid.New()},
		IssuedAsset{Currency: "USD", Issuer: issuerAddress, ChainAssetID: uuid.New()},
		IssuedAsset{Currency: "USD", Issuer: issuerAddress, ChainAssetID: uuid.New()},
	)
	if err == nil || !strings.Contains(err.Error(), "bound twice") {
		t.Fatalf("a duplicated pair must be refused, got %v", err)
	}
}

// TestTrustLineEffectDoesNotVouchForAMissingFeeDebit. The fee is XRP even when
// the payment is not, so an issued movement with no AccountRoot delta for the
// payer means the metadata read was incomplete.
func TestTrustLineEffectDoesNotVouchForAMissingFeeDebit(t *testing.T) {
	decoder, _, _, _ := issuedDecoder(t)
	destination := recipientAddress

	_, err := decoder.Decode(Observation{
		TxHash: testHash(7), LedgerHash: testHash(8), LedgerIndex: 90_000_100,
		TransactionIndex: 1, Account: senderAddress, Destination: &destination,
		TransactionType: "Payment", FeeDrops: "12", TransactionResult: ResultSuccess,
		AffectedNodes: []AffectedNode{
			rippleState("USD", senderAddress, issuerAddress, "1", "4"),
		},
	})
	if err == nil || !strings.Contains(err.Error(), "records no balance change") {
		t.Fatalf("an issued effect must not stand in for the payer's fee debit, got %v", err)
	}
}
