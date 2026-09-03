package ledger

import (
	"encoding/json"
	"errors"
	"math/big"
	"testing"
)

func TestParseExactAmountCanonicalizes(t *testing.T) {
	t.Parallel()

	tests := map[string]string{
		"0":            "0",
		"-0":           "0",
		"001.2300":     "1.23",
		"-001.2300":    "-1.23",
		"1e3":          "1000",
		"1.23e2":       "123",
		"1.23e-2":      "0.0123",
		"0.0000000010": "0.000000001",
	}

	for input, expected := range tests {
		input, expected := input, expected
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			amount, err := ParseExactAmount(input)
			if err != nil {
				t.Fatalf("ParseExactAmount(%q): %v", input, err)
			}
			if got := amount.String(); got != expected {
				t.Fatalf("ParseExactAmount(%q) = %q, want %q", input, got, expected)
			}
		})
	}
}

func TestParseExactAmountRejectsInvalidValues(t *testing.T) {
	t.Parallel()

	for _, input := range []string{"", " 1", "1 ", ".1", "1.", "1.2.3", "NaN", "Inf", "1e9999"} {
		input := input
		t.Run(input, func(t *testing.T) {
			t.Parallel()
			if _, err := ParseExactAmount(input); err == nil {
				t.Fatalf("ParseExactAmount(%q) unexpectedly succeeded", input)
			}
		})
	}
}

func TestExactAmountAtomicUnitsRoundTrip(t *testing.T) {
	t.Parallel()

	amount := mustParseExactAmount("125.500001")
	units, err := amount.AtomicUnits(6)
	if err != nil {
		t.Fatalf("AtomicUnits: %v", err)
	}
	if got, want := units.String(), "125500001"; got != want {
		t.Fatalf("AtomicUnits = %s, want %s", got, want)
	}

	roundTrip, err := ExactAmountFromAtomic(units, 6)
	if err != nil {
		t.Fatalf("ExactAmountFromAtomic: %v", err)
	}
	if got, want := roundTrip.String(), "125.500001"; got != want {
		t.Fatalf("round trip = %s, want %s", got, want)
	}
}

func TestExactAmountAtomicUnitsRejectsExcessPrecision(t *testing.T) {
	t.Parallel()

	_, err := mustParseExactAmount("0.0000001").AtomicUnits(6)
	if !errors.Is(err, ErrExcessPrecision) {
		t.Fatalf("AtomicUnits error = %v, want ErrExcessPrecision", err)
	}
}

func TestExactAmountArithmetic(t *testing.T) {
	t.Parallel()

	sum, err := mustParseExactAmount("1.25").Add(mustParseExactAmount("0.005"))
	if err != nil {
		t.Fatalf("Add: %v", err)
	}
	if got, want := sum.String(), "1.255"; got != want {
		t.Fatalf("sum = %s, want %s", got, want)
	}

	difference, err := sum.Sub(mustParseExactAmount("1.255"))
	if err != nil {
		t.Fatalf("Sub: %v", err)
	}
	if !difference.IsZero() {
		t.Fatalf("difference = %s, want zero", difference)
	}
	if mustParseExactAmount("-2").Cmp(mustParseExactAmount("-1.99")) >= 0 {
		t.Fatal("-2 should compare lower than -1.99")
	}
}

func TestExactAmountCoefficientIsDefensiveCopy(t *testing.T) {
	t.Parallel()

	amount := mustParseExactAmount("12.34")
	copy := amount.Coefficient()
	copy.SetInt64(0)
	if got := amount.String(); got != "12.34" {
		t.Fatalf("mutating coefficient copy changed amount to %s", got)
	}
}

func TestExactAmountJSONUsesStrings(t *testing.T) {
	t.Parallel()

	amount := mustParseExactAmount("9007199254740993.01")
	encoded, err := json.Marshal(amount)
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	if got, want := string(encoded), `"9007199254740993.01"`; got != want {
		t.Fatalf("Marshal = %s, want %s", got, want)
	}

	var decoded ExactAmount
	if err := json.Unmarshal(encoded, &decoded); err != nil {
		t.Fatalf("Unmarshal string: %v", err)
	}
	if decoded.Cmp(amount) != 0 {
		t.Fatalf("decoded = %s, want %s", decoded.String(), amount.String())
	}
	if err := json.Unmarshal([]byte("1.25"), &decoded); err == nil {
		t.Fatal("numeric JSON amount unexpectedly accepted")
	}
}

func TestExactAmountDatabaseValueAndScan(t *testing.T) {
	t.Parallel()

	amount := mustParseExactAmount("-0.000001")
	value, err := amount.Value()
	if err != nil {
		t.Fatalf("Value: %v", err)
	}
	if got, want := value, "-0.000001"; got != want {
		t.Fatalf("Value = %v, want %v", got, want)
	}

	var scanned ExactAmount
	if err := scanned.Scan([]byte("12345678901234567890.0001")); err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if got, want := scanned.String(), "12345678901234567890.0001"; got != want {
		t.Fatalf("Scan = %s, want %s", got, want)
	}
	if err := scanned.Scan(nil); !errors.Is(err, ErrNullAmount) {
		t.Fatalf("Scan(nil) = %v, want ErrNullAmount", err)
	}
}

func TestNewExactAmountCopiesInput(t *testing.T) {
	t.Parallel()

	coefficient := big.NewInt(12300)
	amount, err := NewExactAmount(coefficient, -4)
	if err != nil {
		t.Fatalf("NewExactAmount: %v", err)
	}
	coefficient.SetInt64(0)
	if got, want := amount.String(), "1.23"; got != want {
		t.Fatalf("amount = %s, want %s", got, want)
	}
}

func TestAmountModelValid(t *testing.T) {
	t.Parallel()

	if !AmountModelAtomicInteger.Valid() || !AmountModelXRPLDecimal.Valid() {
		t.Fatal("supported amount model reported invalid")
	}
	if AmountModel("float").Valid() {
		t.Fatal("unsupported amount model reported valid")
	}
}

func mustParseExactAmount(value string) ExactAmount {
	amount, err := ParseExactAmount(value)
	if err != nil {
		panic(err)
	}
	return amount
}
