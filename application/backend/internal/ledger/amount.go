// Package ledger contains chain-neutral, exact monetary value types.
package ledger

import (
	"bytes"
	"database/sql/driver"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"regexp"
	"strconv"
)

// AmountModel describes how a chain represents an asset amount on-chain.
type AmountModel string

const (
	// AmountModelAtomicInteger is used by chains whose canonical on-chain value
	// is an integer and whose display precision is supplied by asset metadata.
	AmountModelAtomicInteger AmountModel = "atomic_integer"
	// AmountModelXRPLDecimal is used by XRPL trust-line assets, whose canonical
	// on-chain value is an exact decimal rather than a fixed-decimal integer.
	AmountModelXRPLDecimal AmountModel = "xrpl_decimal"
)

const (
	maxAmountDigits = 256
	maxAmountScale  = 256
)

var (
	ErrInvalidAmount   = errors.New("invalid exact amount")
	ErrAmountTooLarge  = errors.New("exact amount exceeds supported bounds")
	ErrExcessPrecision = errors.New("amount has more precision than the asset supports")
	ErrNullAmount      = errors.New("exact amount cannot be null")

	decimalPattern = regexp.MustCompile(`^([+-]?)([0-9]+)(?:\.([0-9]+))?(?:[eE]([+-]?[0-9]+))?$`)
	ten            = big.NewInt(10)
)

// ExactAmount stores coefficient × 10^exponent without using floating point.
//
// Values are normalized to a non-positive exponent: positive exponents are
// expanded into the coefficient and insignificant fractional trailing zeroes
// are removed. Zero always has coefficient 0 and exponent 0.
type ExactAmount struct {
	coefficient big.Int
	exponent    int32
}

// NewExactAmount constructs and normalizes an exact amount.
func NewExactAmount(coefficient *big.Int, exponent int32) (ExactAmount, error) {
	if coefficient == nil {
		return ExactAmount{}, fmt.Errorf("%w: missing coefficient", ErrInvalidAmount)
	}
	if exponent < -maxAmountScale || exponent > maxAmountScale {
		return ExactAmount{}, ErrAmountTooLarge
	}

	var normalized big.Int
	normalized.Set(coefficient)
	if normalized.Sign() == 0 {
		return ExactAmount{}, nil
	}

	if exponent > 0 {
		normalized.Mul(&normalized, pow10(uint32(exponent)))
		exponent = 0
	}

	var quotient, remainder big.Int
	for exponent < 0 {
		quotient.QuoRem(&normalized, ten, &remainder)
		if remainder.Sign() != 0 {
			break
		}
		normalized.Set(&quotient)
		exponent++
	}

	if len(new(big.Int).Abs(&normalized).String()) > maxAmountDigits {
		return ExactAmount{}, ErrAmountTooLarge
	}

	return ExactAmount{coefficient: normalized, exponent: exponent}, nil
}

// ParseExactAmount parses a base-10 decimal string, including scientific
// notation, into a canonical exact amount.
func ParseExactAmount(value string) (ExactAmount, error) {
	matches := decimalPattern.FindStringSubmatch(value)
	if matches == nil {
		return ExactAmount{}, fmt.Errorf("%w: %q", ErrInvalidAmount, value)
	}

	digits := matches[2] + matches[3]
	if len(digits) > maxAmountDigits {
		return ExactAmount{}, ErrAmountTooLarge
	}

	coefficient := new(big.Int)
	if _, ok := coefficient.SetString(digits, 10); !ok {
		return ExactAmount{}, fmt.Errorf("%w: %q", ErrInvalidAmount, value)
	}
	if matches[1] == "-" {
		coefficient.Neg(coefficient)
	}

	var scientificExponent int64
	if matches[4] != "" {
		parsed, err := strconv.ParseInt(matches[4], 10, 32)
		if err != nil {
			return ExactAmount{}, fmt.Errorf("%w: invalid exponent", ErrAmountTooLarge)
		}
		scientificExponent = parsed
	}

	exponent := scientificExponent - int64(len(matches[3]))
	if exponent < -maxAmountScale || exponent > maxAmountScale {
		return ExactAmount{}, ErrAmountTooLarge
	}

	return NewExactAmount(coefficient, int32(exponent))
}

// MustParseExactAmount is intended for constants and tests.
func MustParseExactAmount(value string) ExactAmount {
	amount, err := ParseExactAmount(value)
	if err != nil {
		panic(err)
	}
	return amount
}

// Valid reports whether m is a supported on-chain amount model.
func (m AmountModel) Valid() bool {
	return m == AmountModelAtomicInteger || m == AmountModelXRPLDecimal
}

// Coefficient returns a defensive copy of the amount coefficient.
func (a ExactAmount) Coefficient() *big.Int {
	return new(big.Int).Set(&a.coefficient)
}

// Exponent returns the base-10 exponent.
func (a ExactAmount) Exponent() int32 {
	return a.exponent
}

// IsZero reports whether the amount is zero.
func (a ExactAmount) IsZero() bool {
	return a.coefficient.Sign() == 0
}

// Neg returns the additive inverse of a.
func (a ExactAmount) Neg() ExactAmount {
	var coefficient big.Int
	coefficient.Neg(&a.coefficient)
	return ExactAmount{coefficient: coefficient, exponent: a.exponent}
}

// Abs returns the absolute value of a.
func (a ExactAmount) Abs() ExactAmount {
	var coefficient big.Int
	coefficient.Abs(&a.coefficient)
	return ExactAmount{coefficient: coefficient, exponent: a.exponent}
}

// Add returns a+b exactly.
func (a ExactAmount) Add(b ExactAmount) (ExactAmount, error) {
	left, right, exponent := align(a, b)
	left.Add(left, right)
	return NewExactAmount(left, exponent)
}

// Sub returns a-b exactly.
func (a ExactAmount) Sub(b ExactAmount) (ExactAmount, error) {
	return a.Add(b.Neg())
}

// Cmp compares a and b and returns -1, 0, or 1.
func (a ExactAmount) Cmp(b ExactAmount) int {
	left, right, _ := align(a, b)
	return left.Cmp(right)
}

// AtomicUnits converts a human-unit amount into the integer units used by an
// asset with the supplied number of display decimals.
func (a ExactAmount) AtomicUnits(decimals uint32) (*big.Int, error) {
	scale := int64(a.exponent) + int64(decimals)
	if scale < 0 {
		return nil, ErrExcessPrecision
	}
	if scale > maxAmountScale {
		return nil, ErrAmountTooLarge
	}

	units := a.Coefficient()
	units.Mul(units, pow10(uint32(scale)))
	if len(new(big.Int).Abs(units).String()) > maxAmountDigits {
		return nil, ErrAmountTooLarge
	}
	return units, nil
}

// ExactAmountFromAtomic converts integer atomic units into a human-unit exact
// amount using the supplied asset decimals.
func ExactAmountFromAtomic(units *big.Int, decimals uint32) (ExactAmount, error) {
	if decimals > maxAmountScale {
		return ExactAmount{}, ErrAmountTooLarge
	}
	return NewExactAmount(units, -int32(decimals))
}

// String returns the canonical non-scientific decimal representation.
func (a ExactAmount) String() string {
	if a.IsZero() {
		return "0"
	}

	negative := a.coefficient.Sign() < 0
	digits := new(big.Int).Abs(&a.coefficient).String()
	if a.exponent < 0 {
		point := len(digits) + int(a.exponent)
		switch {
		case point > 0:
			digits = digits[:point] + "." + digits[point:]
		default:
			digits = "0." + string(bytes.Repeat([]byte{'0'}, -point)) + digits
		}
	}
	if negative {
		return "-" + digits
	}
	return digits
}

// MarshalText serializes the exact value without precision loss.
func (a ExactAmount) MarshalText() ([]byte, error) {
	return []byte(a.String()), nil
}

// UnmarshalText parses an exact decimal value.
func (a *ExactAmount) UnmarshalText(text []byte) error {
	if a == nil {
		return ErrInvalidAmount
	}
	parsed, err := ParseExactAmount(string(text))
	if err != nil {
		return err
	}
	*a = parsed
	return nil
}

// MarshalJSON always emits a JSON string so callers cannot accidentally route
// money through an IEEE-754 number.
func (a ExactAmount) MarshalJSON() ([]byte, error) {
	return json.Marshal(a.String())
}

// UnmarshalJSON requires the JSON representation to be a string.
func (a *ExactAmount) UnmarshalJSON(data []byte) error {
	var value string
	if err := json.Unmarshal(data, &value); err != nil {
		return fmt.Errorf("%w: amount must be a JSON string", ErrInvalidAmount)
	}
	return a.UnmarshalText([]byte(value))
}

// Value implements driver.Valuer for PostgreSQL NUMERIC columns.
func (a ExactAmount) Value() (driver.Value, error) {
	return a.String(), nil
}

// Scan implements sql.Scanner for PostgreSQL NUMERIC columns.
func (a *ExactAmount) Scan(src any) error {
	switch value := src.(type) {
	case string:
		return a.UnmarshalText([]byte(value))
	case []byte:
		return a.UnmarshalText(value)
	case nil:
		return ErrNullAmount
	default:
		return fmt.Errorf("%w: unsupported database value %T", ErrInvalidAmount, src)
	}
}

func align(a, b ExactAmount) (*big.Int, *big.Int, int32) {
	exponent := min(a.exponent, b.exponent)
	left := a.Coefficient()
	right := b.Coefficient()
	if delta := a.exponent - exponent; delta > 0 {
		left.Mul(left, pow10(uint32(delta)))
	}
	if delta := b.exponent - exponent; delta > 0 {
		right.Mul(right, pow10(uint32(delta)))
	}
	return left, right, exponent
}

func pow10(exponent uint32) *big.Int {
	return new(big.Int).Exp(ten, new(big.Int).SetUint64(uint64(exponent)), nil)
}
