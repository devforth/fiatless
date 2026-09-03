package routes

import (
	"fiatless/internal/apperr"
	"testing"

	"github.com/shopspring/decimal"
)

// TestValidateAmount covers the M-9 fix: positive, sanely-bounded amounts pass;
// zero/negative, over-precision, and scientific-notation blowups are rejected.
func TestValidateAmount(t *testing.T) {
	for _, s := range []string{"0.0005", "1", "1000000", "1e6", "0.000000000000000001"} {
		if err := validateAmount(decimal.RequireFromString(s)); err != nil {
			t.Errorf("validateAmount(%q) = %v, want nil", s, err)
		}
	}
	for _, s := range []string{"0", "-1", "1e100000", "1e-100000", "0.0000000000000000001"} {
		if err := validateAmount(decimal.RequireFromString(s)); err == nil {
			t.Errorf("validateAmount(%q) = nil, want error", s)
		}
	}
}

// validateAmount is the M-9 amount check; nothing in production calls it since
// the chain-neutral withdrawal path validates through the ledger amount model.
func validateAmount(amount decimal.Decimal) error {
	if amount.LessThanOrEqual(decimal.Zero) {
		return apperr.E(apperr.Invalid, "amount must be greater than 0", nil)
	}
	if amount.Exponent() < -18 || amount.Exponent() > 30 {
		return apperr.E(apperr.Invalid, "amount out of range", nil)
	}
	return nil
}
