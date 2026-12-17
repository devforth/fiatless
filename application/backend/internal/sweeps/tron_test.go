package sweeps

import (
	"encoding/hex"
	"errors"
	"math"
	"math/big"
	"strings"
	"testing"

	tronaddress "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	"github.com/devforth/fiatless/application/backend/internal/tronoutbound"
)

const tronNodeTestAddress = "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"

// Encoding all 21 address bytes instead of the trailing 20 silently sends the tokens to an unowned address.
func TestTRC20TransferCalldataDropsTheTronPrefix(t *testing.T) {
	t.Parallel()
	to, err := tronaddress.NewTronAddressFromBase58(tronNodeTestAddress)
	if err != nil {
		t.Fatalf("decode the destination: %v", err)
	}
	raw := to.Bytes()

	data, err := tronoutbound.TRC20TransferData(tronNodeTestAddress, big.NewInt(1_500_000))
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
	amount := new(big.Int).SetBytes(data[36:])
	if amount.Int64() != 1_500_000 {
		t.Fatalf("amount word = %s, want 1500000", amount)
	}
}

// big.Int.FillBytes panics on an oversized amount; the guard turns that into an error.
func TestTRC20TransferCalldataRefusesUnencodableInputs(t *testing.T) {
	t.Parallel()
	for name, destination := range map[string]string{
		"empty":          "",
		"an EVM address": "0x52908400098527886e0f7030069857d2e4169ee7",
		"a bad checksum": "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6u",
		"not an address": "not-an-address",
	} {
		_, err := tronoutbound.TRC20TransferData(destination, big.NewInt(1))
		if err == nil || !strings.Contains(err.Error(), "decode Tron address") {
			t.Fatalf("%s destination: err = %v, want the address-decode refusal", name, err)
		}
	}
	for name, amount := range map[string]*big.Int{
		"nil":      nil,
		"zero":     big.NewInt(0),
		"negative": big.NewInt(-1),
	} {
		_, err := tronoutbound.TRC20TransferData(tronNodeTestAddress, amount)
		if err == nil || !errors.Is(err, tronoutbound.ErrInvalidRequest) ||
			!strings.Contains(err.Error(), "TRC-20 transfer needs a positive amount") {
			t.Fatalf("a %s amount: err = %v, want the positive-amount refusal", name, err)
		}
	}
	tooWide := new(big.Int).Lsh(big.NewInt(1), 256)
	_, err := tronoutbound.TRC20TransferData(tronNodeTestAddress, tooWide)
	if err == nil || !errors.Is(err, tronoutbound.ErrInvalidRequest) ||
		!strings.Contains(err.Error(), "TRC-20 amount needs 257 bits") {
		t.Fatalf("an amount wider than uint256: err = %v, want the width refusal", err)
	}
	maxWord := new(big.Int).Sub(tooWide, big.NewInt(1))
	data, err := tronoutbound.TRC20TransferData(tronNodeTestAddress, maxWord)
	if err != nil {
		t.Fatalf("a full uint256 amount was refused: %v", err)
	}
	if got := new(big.Int).SetBytes(data[36:]); got.Cmp(maxWord) != 0 {
		t.Fatalf("full-width amount round-tripped as %s", got)
	}
}

// Unlike withdrawals, ignore free resources: they may be spent before the pinned plan signs.
func TestFeeCeilingIgnoresAvailableResources(t *testing.T) {
	t.Parallel()
	prices := tronoutbound.FeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 210}

	native, err := TronMaximumFeeSun(TronNativeTransferRequirement(), prices)
	if err != nil {
		t.Fatalf("quote a native ceiling: %v", err)
	}
	if want := TronNativeTransferBytes * 1000; native != want {
		t.Fatalf("native ceiling = %d, want %d (full bandwidth, no discount)", native, want)
	}

	token, err := TronMaximumFeeSun(TronTRC20TransferRequirement(65_000), prices)
	if err != nil {
		t.Fatalf("quote a token ceiling: %v", err)
	}
	if want := TronTRC20TransferBytes*1000 + 65_000*210; token != want {
		t.Fatalf("token ceiling = %d, want %d", token, want)
	}
	if token <= native {
		t.Fatalf("token ceiling %d is not above the native ceiling %d", token, native)
	}
}

// A zero ceiling reserves nothing, so the burn would fall outside the hold.
func TestFeeCeilingRefusesUnusablePrices(t *testing.T) {
	t.Parallel()
	const unusablePrices = "Tron fee prices must both be positive to quote a ceiling"
	for name, prices := range map[string]tronoutbound.FeePrices{
		"no bandwidth price":       {BandwidthPerByte: 0, EnergyPerUnit: 210},
		"no energy price":          {BandwidthPerByte: 1000, EnergyPerUnit: 0},
		"neither":                  {},
		"negative bandwidth price": {BandwidthPerByte: -1000, EnergyPerUnit: 210},
	} {
		_, err := TronMaximumFeeSun(TronNativeTransferRequirement(), prices)
		if err == nil || !strings.Contains(err.Error(), unusablePrices) {
			t.Fatalf("%s: err = %v, want %q", name, err, unusablePrices)
		}
	}

	prices := tronoutbound.FeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 210}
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
		_, err := TronMaximumFeeSun(test.requirement, prices)
		if err == nil || !strings.Contains(err.Error(), test.want) {
			t.Fatalf("%s: err = %v, want %q", test.name, err, test.want)
		}
	}
}

// Both operands come from the node; a silent int64 wrap would under-reserve.
func TestFeeCeilingOverflowsLoudly(t *testing.T) {
	t.Parallel()
	if _, err := TronMaximumFeeSun(
		TronTRC20TransferRequirement(math.MaxInt64/2),
		tronoutbound.FeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 1000},
	); err == nil {
		t.Fatal("an overflowing energy fee produced a ceiling")
	}
	if _, err := TronMaximumFeeSun(
		TronFeeRequirement{Bandwidth: math.MaxInt64},
		tronoutbound.FeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 210},
	); err == nil {
		t.Fatal("an overflowing bandwidth fee produced a ceiling")
	}
	if _, err := TronMaximumFeeSun(
		TronFeeRequirement{Bandwidth: 400, Energy: 1_000_000},
		tronoutbound.FeePrices{BandwidthPerByte: 1000, EnergyPerUnit: 1000},
	); err != nil {
		t.Fatalf("a large but representable ceiling was refused: %v", err)
	}
}

// These feed a ceiling pinned before signing: never lower them to the measured sizes.
func TestTransactionSizesAreOverEstimates(t *testing.T) {
	t.Parallel()
	const measuredNative, measuredTRC20 = 270, 345
	if TronNativeTransferBytes <= measuredNative {
		t.Fatalf("native size %d does not exceed the measured %d",
			TronNativeTransferBytes, measuredNative)
	}
	if TronTRC20TransferBytes <= measuredTRC20 {
		t.Fatalf("TRC-20 size %d does not exceed the measured %d",
			TronTRC20TransferBytes, measuredTRC20)
	}
	if TronTRC20TransferBytes <= TronNativeTransferBytes {
		t.Fatal("the TRC-20 size estimate is not above the native one")
	}
}
