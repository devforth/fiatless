package evmsweep

import (
	"encoding/hex"
	"errors"
	"math"
	"math/big"
	"strings"
	"testing"

	"fiatless/internal/tronoutbound"
	tronaddress "fiatless/pkg/blockchains/tron/address"
)

// TestTRC20TransferCalldataDropsTheTronPrefix is the worst bug available on this
// path, and it produces no error anywhere.
//
// TRC-20 shares ERC-20's ABI, so reusing an EVM encoder is the obvious move. A
// Tron address is 21 bytes with a 0x41 prefix and the ABI word is the trailing
// 20. Encode all 21 and the word shifts by a byte: the tokens go to a different,
// unowned address. The transaction SUCCEEDS on chain, the sweep settles, the
// ledger records a completed transfer — and the funds are gone.
//
// The encoder now lives in tronoutbound and is shared with the code that signs
// these calls, so this exercises it through the sweep lane's own entry point --
// which is what proves the two agree.
func TestTRC20TransferCalldataDropsTheTronPrefix(t *testing.T) {
	to, err := tronaddress.NewTronAddressFromBase58(tronNodeTestAddress)
	if err != nil {
		t.Fatalf("decode the destination: %v", err)
	}
	raw := to.Bytes()

	data, err := tronTRC20TransferCalldataFor(tronNodeTestAddress, big.NewInt(1_500_000))
	if err != nil {
		t.Fatalf("encode transfer: %v", err)
	}
	if len(data) != 68 {
		t.Fatalf("calldata is %d bytes, want 68 (4 selector + 2 words)", len(data))
	}
	if got := hex.EncodeToString(data[:4]); got != "a9059cbb" {
		t.Fatalf("selector = %s, want a9059cbb", got)
	}
	// The address word: 12 zero bytes then the trailing 20 of the 21-byte form.
	for index, b := range data[4:16] {
		if b != 0 {
			t.Fatalf("address pad byte %d is %#x, want 0", index, b)
		}
	}
	if got, want := hex.EncodeToString(data[16:36]), hex.EncodeToString(raw[1:]); got != want {
		t.Fatalf("address word = %s, want %s (the 0x41 prefix must be dropped)", got, want)
	}
	// The amount word, right-aligned.
	amount := new(big.Int).SetBytes(data[36:])
	if amount.Int64() != 1_500_000 {
		t.Fatalf("amount word = %s, want 1500000", amount)
	}
}

// TestTRC20TransferCalldataRefusesUnencodableInputs proves it fails closed rather
// than encoding something plausible.
//
// The oversized-amount case is not merely cosmetic: the encoder ends in
// big.Int.FillBytes, which PANICS when the value does not fit its buffer. The
// guard is what turns that into an error.
func TestTRC20TransferCalldataRefusesUnencodableInputs(t *testing.T) {
	for name, destination := range map[string]string{
		"empty":          "",
		"an EVM address": "0x52908400098527886e0f7030069857d2e4169ee7",
		"a bad checksum": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6u",
		"not an address": "not-an-address",
	} {
		// The refusal must come from decoding the destination. A refusal naming
		// the amount would mean the address never reached base58check at all.
		_, err := tronTRC20TransferCalldataFor(destination, big.NewInt(1))
		if err == nil || !strings.Contains(err.Error(), "decode Tron address") {
			t.Fatalf("%s destination: err = %v, want the address-decode refusal", name, err)
		}
	}
	for name, amount := range map[string]*big.Int{
		"nil":      nil,
		"zero":     big.NewInt(0),
		"negative": big.NewInt(-1),
	} {
		_, err := tronTRC20TransferCalldataFor(tronNodeTestAddress, amount)
		if err == nil || !errors.Is(err, tronoutbound.ErrInvalidRequest) ||
			!strings.Contains(err.Error(), "TRC-20 transfer needs a positive amount") {
			t.Fatalf("a %s amount: err = %v, want the positive-amount refusal", name, err)
		}
	}
	// 257 bits cannot fit a uint256 word. Without the guard this panics.
	tooWide := new(big.Int).Lsh(big.NewInt(1), 256)
	_, err := tronTRC20TransferCalldataFor(tronNodeTestAddress, tooWide)
	if err == nil || !errors.Is(err, tronoutbound.ErrInvalidRequest) ||
		!strings.Contains(err.Error(), "TRC-20 amount needs 257 bits") {
		t.Fatalf("an amount wider than uint256: err = %v, want the width refusal", err)
	}
	// Exactly 256 bits must still encode.
	maxWord := new(big.Int).Sub(tooWide, big.NewInt(1))
	data, err := tronTRC20TransferCalldataFor(tronNodeTestAddress, maxWord)
	if err != nil {
		t.Fatalf("a full uint256 amount was refused: %v", err)
	}
	if got := new(big.Int).SetBytes(data[36:]); got.Cmp(maxWord) != 0 {
		t.Fatalf("full-width amount round-tripped as %s", got)
	}
}

// TestFeeCeilingIgnoresAvailableResources pins the design decision, because the
// opposite is what the shipped withdrawal path does and looks more correct.
//
// A withdrawal prices and sends in one breath, so subtracting the sender's free
// bandwidth is exact. A sweep pins the ceiling into an immutable row and signs
// later, and free bandwidth regenerates and is spent by anything else the address
// does in between. A ceiling computed from resources since consumed is a ceiling
// the real fee EXCEEDS — so the transaction burns TRX the reservation never
// covered.
//
// The function therefore takes no resource argument at all. This test exists so
// that adding one is a deliberate act with a failing test attached, not a tidy-up.
func TestFeeCeilingIgnoresAvailableResources(t *testing.T) {
	prices := TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 210}

	native, err := tronMaximumFeeSun(TronNativeTransferRequirement(), prices)
	if err != nil {
		t.Fatalf("quote a native ceiling: %v", err)
	}
	// Full bandwidth charged, no discount for a staked address.
	if want := tronNativeTransferBytes * 1000; native != want {
		t.Fatalf("native ceiling = %d, want %d (full bandwidth, no discount)", native, want)
	}

	token, err := tronMaximumFeeSun(TronTRC20TransferRequirement(65_000), prices)
	if err != nil {
		t.Fatalf("quote a token ceiling: %v", err)
	}
	if want := tronTRC20TransferBytes*1000 + 65_000*210; token != want {
		t.Fatalf("token ceiling = %d, want %d", token, want)
	}
	// A token transfer must cost strictly more than a native one, or the energy
	// term is being dropped.
	if token <= native {
		t.Fatalf("token ceiling %d is not above the native ceiling %d", token, native)
	}
}

// TestFeeCeilingRefusesUnusablePrices proves a missing or zero price cannot
// produce a zero ceiling.
//
// A zero ceiling would mean a plan asserting the sweep costs nothing: the
// reservation would hold nothing, the transaction would burn TRX outside the
// hold, and the schema's conservation identity would be satisfied by a fee of
// zero. Refusing to quote is the only safe answer.
func TestFeeCeilingRefusesUnusablePrices(t *testing.T) {
	const unusablePrices = "Tron fee prices must both be positive to quote a ceiling"
	for name, prices := range map[string]TronFeePrices{
		"no bandwidth price":       {BandwidthPerByte: 0, EnergyPerUnit: 210},
		"no energy price":          {BandwidthPerByte: 1000, EnergyPerUnit: 0},
		"neither":                  {},
		"negative bandwidth price": {BandwidthPerByte: -1000, EnergyPerUnit: 210},
	} {
		_, err := tronMaximumFeeSun(TronNativeTransferRequirement(), prices)
		if err == nil || !strings.Contains(err.Error(), unusablePrices) {
			t.Fatalf("%s: err = %v, want %q", name, err, unusablePrices)
		}
	}

	prices := TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 210}
	for _, test := range []struct {
		name        string
		requirement TronFeeRequirement
		want        string
	}{
		{
			name:        "zero bandwidth",
			requirement: TronFeeRequirement{Bandwidth: 0},
			want:        "Tron fee requirement needs a positive transaction size",
		},
		{
			name:        "negative bandwidth",
			requirement: TronFeeRequirement{Bandwidth: -1},
			want:        "Tron fee requirement needs a positive transaction size",
		},
		{
			name:        "negative energy",
			requirement: TronFeeRequirement{Bandwidth: 320, Energy: -1},
			want:        "Tron fee requirement energy cannot be negative",
		},
	} {
		_, err := tronMaximumFeeSun(test.requirement, prices)
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%s: err = %v, want %q", test.name, err, test.want)
		}
	}
}

// TestFeeCeilingOverflowsLoudly covers the direction that loses money.
//
// Both operands come from a node: a governance-set price and a constant-call
// energy estimate. Neither is bounded by anything this process controls, so a
// silent int64 wrap could turn two large inputs into a small or negative ceiling
// — under-reserving rather than failing.
func TestFeeCeilingOverflowsLoudly(t *testing.T) {
	if _, err := tronMaximumFeeSun(
		TronTRC20TransferRequirement(math.MaxInt64/2),
		TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 1000},
	); err == nil {
		t.Fatal("an overflowing energy fee produced a ceiling")
	}
	if _, err := tronMaximumFeeSun(
		TronFeeRequirement{Bandwidth: math.MaxInt64},
		TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 210},
	); err == nil {
		t.Fatal("an overflowing bandwidth fee produced a ceiling")
	}
	// And the guard itself must be right: a large-but-valid product still quotes.
	if _, err := tronMaximumFeeSun(
		TronFeeRequirement{Bandwidth: 400, Energy: 1_000_000},
		TronFeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 1000},
	); err != nil {
		t.Fatalf("a large but representable ceiling was refused: %v", err)
	}
}

// TestTransactionSizesAreOverEstimates guards the constants' direction.
//
// They feed a ceiling pinned before signing, so they must exceed the real
// transaction size. Measured sizes are ~270 bytes native and ~345 for a TRC-20
// transfer; if someone "corrects" these down to the measured values, a
// transaction that encodes slightly larger than expected exceeds its own hold.
func TestTransactionSizesAreOverEstimates(t *testing.T) {
	const measuredNative, measuredTRC20 = 270, 345
	if tronNativeTransferBytes <= measuredNative {
		t.Fatalf("native size %d does not exceed the measured %d",
			tronNativeTransferBytes, measuredNative)
	}
	if tronTRC20TransferBytes <= measuredTRC20 {
		t.Fatalf("TRC-20 size %d does not exceed the measured %d",
			tronTRC20TransferBytes, measuredTRC20)
	}
	// A TRC-20 transfer carries 68 bytes of calldata a native transfer does not,
	// so its size estimate must be the larger of the two.
	if tronTRC20TransferBytes <= tronNativeTransferBytes {
		t.Fatal("the TRC-20 size estimate is not above the native one")
	}
}
