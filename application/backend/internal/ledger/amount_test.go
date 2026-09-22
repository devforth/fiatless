package ledger

import (
	"encoding/json"
	"errors"
	"math/big"
	"strings"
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

// TestExactAmountArithmeticScalesEitherOperand pins align()'s two arms.
//
// Every fixture in this file until now put the finer-grained amount SECOND, so
// `delta` at amount.go:289 was zero in all four call sites and the statement
// that scales the right operand never ran. Deleting it left the suite green
// while Add("0.005", "1.25") returned 0.130 instead of 1.255.
//
// The value assertions are the point, not the symmetry: a mirror alone is
// blind to min->max at amount.go:283, where both orders return the same wrong
// answer.
func TestExactAmountArithmeticScalesEitherOperand(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name         string
		left, right  string
		sum, differe string
	}{
		{"coarse left, fine right", "1.25", "0.005", "1.255", "1.245"},
		{"fine left, coarse right", "0.005", "1.25", "1.255", "-1.245"},
		{"whole left, fractional right", "2", "0.0001", "2.0001", "1.9999"},
		{"fractional left, whole right", "0.0001", "2", "2.0001", "-1.9999"},
		{"negative coarse, fine", "-1.25", "0.005", "-1.245", "-1.255"},
		{"equal scales", "1.20", "0.05", "1.25", "1.15"},
	}

	for _, test := range tests {
		test := test
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()
			left, right := mustParseExactAmount(test.left), mustParseExactAmount(test.right)

			sum, err := left.Add(right)
			if err != nil {
				t.Fatalf("%s + %s: %v", test.left, test.right, err)
			}
			if got := sum.String(); got != test.sum {
				t.Fatalf("%s + %s = %s, want %s", test.left, test.right, got, test.sum)
			}

			difference, err := left.Sub(right)
			if err != nil {
				t.Fatalf("%s - %s: %v", test.left, test.right, err)
			}
			if got := difference.String(); got != test.differe {
				t.Fatalf("%s - %s = %s, want %s", test.left, test.right, got, test.differe)
			}

			// Addition commutes; subtraction anti-commutes. Both readings must
			// hold whichever operand carried the finer exponent.
			mirror, err := right.Add(left)
			if err != nil {
				t.Fatalf("%s + %s: %v", test.right, test.left, err)
			}
			if mirror.Cmp(sum) != 0 {
				t.Fatalf("%s + %s = %s but %s + %s = %s",
					test.left, test.right, sum, test.right, test.left, mirror)
			}
			reversed, err := right.Sub(left)
			if err != nil {
				t.Fatalf("%s - %s: %v", test.right, test.left, err)
			}
			if negated, err := reversed.Add(difference); err != nil || !negated.IsZero() {
				t.Fatalf("(%s - %s) + (%s - %s) = %v (err %v), want 0",
					test.right, test.left, test.left, test.right, negated, err)
			}
		})
	}
}

// TestExactAmountBoundsAdmitTheLimitAndRefuseOneBeyond pins every `> max` and
// `< -max` guard in this file AT its limit.
//
// Without a value exactly on the bound, `>` and `>=` are indistinguishable: the
// suite had fixtures either side of all nine guards and none on them, so every
// one of those comparisons could be loosened by a character and stay green.
// Each row names the guard it holds.
func TestExactAmountBoundsAdmitTheLimitAndRefuseOneBeyond(t *testing.T) {
	t.Parallel()

	const scale = maxAmountScale // 256
	digitsAtLimit := strings.Repeat("9", maxAmountDigits)
	digitsOverLimit := strings.Repeat("9", maxAmountDigits+1)

	t.Run("NewExactAmount exponent bounds", func(t *testing.T) {
		t.Parallel()
		// amount.go:57 -- `exponent < -maxAmountScale || exponent > maxAmountScale`.
		// The positive limit needs a zero coefficient: a non-zero one normalizes
		// by pow10(256) and is then refused by the digit guard instead.
		if _, err := NewExactAmount(big.NewInt(1), -scale); err != nil {
			t.Fatalf("exponent -%d is the limit and must be admitted: %v", scale, err)
		}
		if _, err := NewExactAmount(big.NewInt(0), scale); err != nil {
			t.Fatalf("exponent %d is the limit and must be admitted: %v", scale, err)
		}
		if _, err := NewExactAmount(big.NewInt(1), -scale-1); !errors.Is(err, ErrAmountTooLarge) {
			t.Fatalf("exponent -%d = %v, want ErrAmountTooLarge", scale+1, err)
		}
		if _, err := NewExactAmount(big.NewInt(0), scale+1); !errors.Is(err, ErrAmountTooLarge) {
			t.Fatalf("exponent %d = %v, want ErrAmountTooLarge", scale+1, err)
		}
	})

	t.Run("NewExactAmount digit bound", func(t *testing.T) {
		t.Parallel()
		// amount.go:82 -- `len(...) > maxAmountDigits` on the normalized value.
		atLimit, ok := new(big.Int).SetString(digitsAtLimit, 10)
		if !ok {
			t.Fatal("fixture is not a number")
		}
		if _, err := NewExactAmount(atLimit, 0); err != nil {
			t.Fatalf("%d digits is the limit and must be admitted: %v", maxAmountDigits, err)
		}
		overLimit, _ := new(big.Int).SetString(digitsOverLimit, 10)
		if _, err := NewExactAmount(overLimit, 0); !errors.Is(err, ErrAmountTooLarge) {
			t.Fatalf("%d digits = %v, want ErrAmountTooLarge", maxAmountDigits+1, err)
		}
	})

	t.Run("ParseExactAmount digit and scale bounds", func(t *testing.T) {
		t.Parallel()
		// amount.go:98 -- the digit guard on the parsed text.
		if _, err := ParseExactAmount(digitsAtLimit); err != nil {
			t.Fatalf("parsing %d digits must succeed: %v", maxAmountDigits, err)
		}
		if _, err := ParseExactAmount(digitsOverLimit); !errors.Is(err, ErrAmountTooLarge) {
			t.Fatalf("parsing %d digits = %v, want ErrAmountTooLarge", maxAmountDigits+1, err)
		}
		// amount.go:120 -- the scale guard, reachable at the bound only through
		// scientific notation: a literal 0.000…1 carries 257 digits and is
		// refused by the guard above before this one is reached.
		for _, admitted := range []string{"1e-256", "0e256"} {
			if _, err := ParseExactAmount(admitted); err != nil {
				t.Fatalf("%s sits on the scale limit and must be admitted: %v", admitted, err)
			}
		}
		for _, refused := range []string{"1e-257", "1e257"} {
			if _, err := ParseExactAmount(refused); !errors.Is(err, ErrAmountTooLarge) {
				t.Fatalf("%s = %v, want ErrAmountTooLarge", refused, err)
			}
		}
	})

	t.Run("AtomicUnits scale and digit bounds", func(t *testing.T) {
		t.Parallel()
		// amount.go:186 -- `scale > maxAmountScale`, where scale = exponent+decimals.
		if _, err := mustParseExactAmount("0").AtomicUnits(scale); err != nil {
			t.Fatalf("scale %d is the limit and must be admitted: %v", scale, err)
		}
		if _, err := mustParseExactAmount("0").AtomicUnits(scale + 1); !errors.Is(err, ErrAmountTooLarge) {
			t.Fatalf("scale %d = %v, want ErrAmountTooLarge", scale+1, err)
		}
		// amount.go:192 -- the digit guard after scaling.
		if _, err := mustParseExactAmount("1e255").AtomicUnits(0); err != nil {
			t.Fatalf("256 digits after scaling must be admitted: %v", err)
		}
	})

	t.Run("ExactAmountFromAtomic decimals bound", func(t *testing.T) {
		t.Parallel()
		// amount.go:201 -- `decimals > maxAmountScale`.
		if _, err := ExactAmountFromAtomic(big.NewInt(1), scale); err != nil {
			t.Fatalf("decimals %d is the limit and must be admitted: %v", scale, err)
		}
		if _, err := ExactAmountFromAtomic(big.NewInt(1), scale+1); !errors.Is(err, ErrAmountTooLarge) {
			t.Fatalf("decimals %d = %v, want ErrAmountTooLarge", scale+1, err)
		}
	})
}
