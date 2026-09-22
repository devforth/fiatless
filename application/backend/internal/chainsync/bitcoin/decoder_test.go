package bitcoin

import (
	"errors"
	"strings"
	"testing"

	"fiatless/internal/models"

	"github.com/google/uuid"
)

// Two are mixed-case base58check, so the case-folding test can fail.
const (
	p2pkhAddress   = "1BvBMSEYstWetqTFn5Au4m4GFg7xJaNVN2"
	p2shAddress    = "3J98t1WpEZ73CNmQviecrnyiWrnqRhWNLy"
	bech32Address  = "bc1qw508d6qejxtdg4y5r3zarvary0c5xw7kv8f3t4"
	bech32MAddress = "bc1p5cyxnuxmeuwuvkwfem96lqzszd02n6xdcjrs20cac6yqjjwudpxqkedrcr"
)

func testDecoder(t *testing.T) (*Decoder, uuid.UUID) {
	t.Helper()
	assetID := uuid.New()
	decoder, err := NewDecoder(Asset{ChainAssetID: assetID})
	if err != nil {
		t.Fatalf("new Bitcoin decoder: %v", err)
	}
	return decoder, assetID
}

func bareHash(seed byte) string {
	const digits = "0123456789abcdef"
	raw := make([]byte, 32)
	raw[31] = seed
	out := make([]byte, 0, 64)
	for _, b := range raw {
		out = append(out, digits[b>>4], digits[b&0x0f])
	}
	return string(out)
}

func prefixedHash(seed byte) string { return "0x" + bareHash(seed) }

func TestDecodeTwoInTwoOutBalancesAndChargesFee(t *testing.T) {
	decoder, assetID := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxID: prefixedHash(1), BlockHash: prefixedHash(2),
		BlockNumber: 800_000, TransactionIndex: 4,
		Inputs: []Input{
			{PrevTxID: prefixedHash(10), PrevVout: 0, Address: p2pkhAddress, ValueSat: 100_000},
			{PrevTxID: prefixedHash(11), PrevVout: 3, Address: bech32Address, ValueSat: 50_000},
		},
		Outputs: []Output{
			{Index: 0, Address: p2shAddress, ValueSat: 120_000},
			{Index: 1, Address: bech32MAddress, ValueSat: 25_000},
		},
	})
	if err != nil {
		t.Fatalf("decode 2-in-2-out: %v", err)
	}

	if decoded.SenderAddress != "" || decoded.RecipientAddress != nil {
		t.Fatalf("decoded parties = %q -> %v", decoded.SenderAddress, decoded.RecipientAddress)
	}
	if !decoded.Succeeded {
		t.Fatal("a transaction in a block was decoded as failed")
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindTransfer {
		t.Fatalf("events = %#v", decoded.Events)
	}
	event := decoded.Events[0]
	if event.EventKey != decoded.TxHash || event.TxID != decoded.TxHash {
		t.Fatalf("event identity = %s / %s, want %s", event.EventKey, event.TxID, decoded.TxHash)
	}
	if len(event.Effects) != 4 {
		t.Fatalf("effects = %d, want 2 debits + 2 credits", len(event.Effects))
	}

	seen := make(map[string]struct{}, len(event.Effects))
	for index, effect := range event.Effects {
		if _, duplicate := seen[effect.EffectKey]; duplicate {
			t.Fatalf("effect key %s appears twice", effect.EffectKey)
		}
		seen[effect.EffectKey] = struct{}{}
		if effect.EffectIndex != index {
			t.Fatalf("effect %s has index %d, want %d", effect.EffectKey, effect.EffectIndex, index)
		}
		if effect.ChainAssetID != assetID {
			t.Fatalf("effect %s used a foreign chain asset", effect.EffectKey)
		}
		if effect.Kind != models.ChainEffectKindBalanceDelta {
			t.Fatalf("effect %s kind = %s", effect.EffectKey, effect.Kind)
		}
	}

	// Same address, two outpoints: must be two distinct debits.
	expected := []struct {
		key, address, raw, display string
	}{
		{"in:" + prefixedHash(10) + ":0", p2pkhAddress, "-100000", "-0.001"},
		{"in:" + prefixedHash(11) + ":3", bech32Address, "-50000", "-0.0005"},
		{"out:0", p2shAddress, "120000", "0.0012"},
		{"out:1", bech32MAddress, "25000", "0.00025"},
	}
	for index, want := range expected {
		got := event.Effects[index]
		if got.EffectKey != want.key || got.Address != want.address ||
			got.RawAmount != want.raw || got.Amount.String() != want.display {
			t.Fatalf("effect %d = %s %s %s %s, want %s %s %s %s",
				index, got.EffectKey, got.Address, got.RawAmount, got.Amount.String(),
				want.key, want.address, want.raw, want.display)
		}
	}

	if decoded.RawFee == nil || *decoded.RawFee != "5000" {
		t.Fatalf("raw fee = %v, want 5000", decoded.RawFee)
	}
	if decoded.Fee == nil || decoded.Fee.String() != "0.00005" {
		t.Fatalf("fee = %v, want 0.00005 BTC", decoded.Fee)
	}
}

func TestDecodeCoinbaseCreditsOnlyAndChargesNoFee(t *testing.T) {
	decoder, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxID: prefixedHash(3), BlockHash: prefixedHash(2),
		BlockNumber: 800_000, TransactionIndex: 0, IsCoinbase: true,
		Outputs: []Output{
			{Index: 0, Address: bech32Address, ValueSat: 312_500_000},
			// The witness commitment: zero value, no address, so no effect.
			{Index: 1, ValueSat: 0},
		},
	})
	if err != nil {
		t.Fatalf("decode coinbase: %v", err)
	}
	if decoded.Fee != nil || decoded.RawFee != nil {
		t.Fatalf("coinbase charged a fee: %v / %v", decoded.Fee, decoded.RawFee)
	}
	effects := decoded.Events[0].Effects
	if len(effects) != 1 {
		t.Fatalf("coinbase effects = %#v, want the single subsidy credit", effects)
	}
	if effects[0].RawAmount != "312500000" || effects[0].Amount.String() != "3.125" {
		t.Fatalf("subsidy = %s / %s", effects[0].RawAmount, effects[0].Amount.String())
	}
}

func TestDecodeAddresslessOutputStillCountsTowardTheFee(t *testing.T) {
	decoder, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxID: prefixedHash(4), BlockHash: prefixedHash(2), BlockNumber: 800_001,
		Inputs: []Input{
			{PrevTxID: prefixedHash(12), PrevVout: 1, Address: p2pkhAddress, ValueSat: 100_000},
		},
		Outputs: []Output{
			{Index: 0, Address: "  ", ValueSat: 60_000}, // no decodable address
			{Index: 1, Address: p2shAddress, ValueSat: 30_000},
		},
	})
	if err != nil {
		t.Fatalf("decode addressless output: %v", err)
	}
	if len(decoded.Events[0].Effects) != 2 {
		t.Fatalf("effects = %#v, want one debit and one attributable credit",
			decoded.Events[0].Effects)
	}
	if decoded.RawFee == nil || *decoded.RawFee != "10000" {
		t.Fatalf("fee = %v, want 10000 — the addressless output was not counted",
			decoded.RawFee)
	}
}

func TestDecodeDoesNotCaseFoldAddresses(t *testing.T) {
	decoder, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxID: prefixedHash(5), BlockHash: prefixedHash(2), BlockNumber: 800_002,
		Inputs: []Input{
			{PrevTxID: prefixedHash(13), PrevVout: 0, Address: p2shAddress, ValueSat: 10_000},
		},
		Outputs: []Output{{Index: 0, Address: p2pkhAddress, ValueSat: 9_000}},
	})
	if err != nil {
		t.Fatalf("decode mixed-case addresses: %v", err)
	}
	debit, credit := decoded.Events[0].Effects[0], decoded.Events[0].Effects[1]
	if debit.Address != p2shAddress || credit.Address != p2pkhAddress {
		t.Fatalf("addresses = %s / %s, want %s / %s",
			debit.Address, credit.Address, p2shAddress, p2pkhAddress)
	}
	// Anti-vacuity: the fixtures must contain case to lose.
	if p2shAddress == strings.ToLower(p2shAddress) ||
		p2pkhAddress == strings.ToUpper(p2pkhAddress) {
		t.Fatal("test fixtures are case-insensitive and cannot detect folding")
	}
}

func TestDecodeNormalizesBareHexHashes(t *testing.T) {
	decoder, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxID:        strings.ToUpper(bareHash(6)), // some proxies emit uppercase
		BlockHash:   bareHash(2),
		BlockNumber: 800_003,
		Inputs: []Input{
			{PrevTxID: bareHash(14), PrevVout: 2, Address: bech32Address, ValueSat: 7_000},
		},
		Outputs: []Output{{Index: 0, Address: p2pkhAddress, ValueSat: 6_000}},
	})
	if err != nil {
		t.Fatalf("decode bare-hex hashes: %v", err)
	}
	if decoded.TxHash != prefixedHash(6) {
		t.Fatalf("tx hash = %s, want %s", decoded.TxHash, prefixedHash(6))
	}
	if decoded.BlockHash != prefixedHash(2) {
		t.Fatalf("block hash = %s, want %s", decoded.BlockHash, prefixedHash(2))
	}
	if want := "in:" + prefixedHash(14) + ":2"; decoded.Events[0].Effects[0].EffectKey != want {
		t.Fatalf("effect key = %s, want %s", decoded.Events[0].Effects[0].EffectKey, want)
	}
}

func TestDecodeRejectsInconsistentObservations(t *testing.T) {
	decoder, _ := testDecoder(t)
	base := Observation{
		TxID: prefixedHash(7), BlockHash: prefixedHash(2), BlockNumber: 800_004,
		Inputs: []Input{
			{PrevTxID: prefixedHash(15), PrevVout: 0, Address: p2pkhAddress, ValueSat: 10_000},
		},
		Outputs: []Output{{Index: 0, Address: p2shAddress, ValueSat: 9_000}},
	}

	for _, test := range []struct {
		name   string
		mutate func(*Observation)
	}{
		{"duplicate outpoint", func(o *Observation) {
			o.Inputs = append(o.Inputs, Input{
				PrevTxID: prefixedHash(15), PrevVout: 0,
				Address: p2pkhAddress, ValueSat: 10_000,
			})
		}},
		{"outputs exceed inputs", func(o *Observation) {
			o.Outputs = []Output{{Index: 0, Address: p2shAddress, ValueSat: 20_000}}
		}},
		{"negative input value", func(o *Observation) { o.Inputs[0].ValueSat = -1 }},
		{"negative output value", func(o *Observation) { o.Outputs[0].ValueSat = -1 }},
		{"no outputs", func(o *Observation) { o.Outputs = nil }},
		{"zero transaction id", func(o *Observation) { o.TxID = strings.Repeat("0", 64) }},
		{"short transaction id", func(o *Observation) { o.TxID = "0xabcd" }},
		{"non-hex block hash", func(o *Observation) { o.BlockHash = strings.Repeat("z", 64) }},
		{"unresolvable outpoint hash", func(o *Observation) { o.Inputs[0].PrevTxID = "" }},
		{"value above the total supply", func(o *Observation) {
			o.Inputs[0].ValueSat = maxMoneySat + 1
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			observation := base
			// Copy: the mutators write into Inputs, and a shared backing array leaks between cases.
			observation.Inputs = append([]Input(nil), base.Inputs...)
			observation.Outputs = append([]Output(nil), base.Outputs...)
			test.mutate(&observation)
			if _, err := decoder.Decode(observation); err == nil {
				t.Fatal("decoder accepted an inconsistent observation")
			} else if !errors.Is(err, ErrInvalidObservation) {
				t.Fatalf("error = %v, want ErrInvalidObservation", err)
			}
		})
	}
}

func TestNewDecoderRequiresANativeAsset(t *testing.T) {
	if _, err := NewDecoder(Asset{}); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("missing asset error = %v", err)
	}
	var uninitialized *Decoder
	if _, err := uninitialized.Decode(Observation{}); !errors.Is(err, ErrInvalidConfiguration) {
		t.Fatalf("nil decoder error = %v", err)
	}
}

// P2PK and bare-multisig spends arrive with no address.
func TestAnUnattributableInputDoesNotHaltTheScanner(t *testing.T) {
	decoder, _ := testDecoder(t)
	observation := Observation{
		TxID: prefixedHash(31), BlockHash: prefixedHash(2), BlockNumber: 800_009,
	}
	observation.Inputs = []Input{
		{PrevTxID: prefixedHash(21), PrevVout: 0, Address: "", ValueSat: 10_000},
		{PrevTxID: prefixedHash(22), PrevVout: 1, Address: p2pkhAddress, ValueSat: 10_000},
	}
	observation.Outputs = []Output{{Index: 0, Address: p2shAddress, ValueSat: 19_000}}

	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("an unattributable input halted the decoder: %v", err)
	}
	if decoded.Fee == nil || decoded.Fee.String() != "0.00001" {
		t.Fatalf("fee = %v, want 0.00001 — the unattributable input must still count",
			decoded.Fee)
	}
	effects := decoded.Events[0].Effects
	if len(effects) != 2 {
		t.Fatalf("effects = %d, want 2 (one attributable debit, one credit)", len(effects))
	}
	for _, effect := range effects {
		if effect.Address == "" {
			t.Fatal("an effect was emitted with no address")
		}
	}
}

// Zero-value outputs (OP_RETURN) are consensus-valid and spendable; refusing one halts the scanner.
func TestAZeroValueOutputIsNotAnError(t *testing.T) {
	decoder, _ := testDecoder(t)
	observation := Observation{
		TxID: prefixedHash(32), BlockHash: prefixedHash(2), BlockNumber: 800_010,
		Inputs: []Input{
			{PrevTxID: prefixedHash(15), PrevVout: 0, Address: p2pkhAddress, ValueSat: 10_000},
		},
		Outputs: []Output{
			{Index: 0, Address: p2shAddress, ValueSat: 9_000},
			{Index: 1, Address: "", ValueSat: 0},
		},
	}

	decoded, err := decoder.Decode(observation)
	if err != nil {
		t.Fatalf("a zero-value output halted the decoder: %v", err)
	}
	for _, effect := range decoded.Events[0].Effects {
		if effect.Amount.IsZero() {
			t.Fatal("a zero-value output produced a balance effect")
		}
	}
}
