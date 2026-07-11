package routes

import (
	"testing"

	"github.com/shopspring/decimal"
)

// TestValidateAmount covers the M-9 fix: positive, sanely-bounded amounts pass;
// zero/negative, over-precision, and scientific-notation blowups are rejected.
func TestValidateAmount(t *testing.T) {
	for _, s := range []string{"0.0005", "1", "1000000", "1e6", "0.000000000000000001"} {
		if err := ValidateAmount(decimal.RequireFromString(s)); err != nil {
			t.Errorf("ValidateAmount(%q) = %v, want nil", s, err)
		}
	}
	for _, s := range []string{"0", "-1", "1e100000", "1e-100000", "0.0000000000000000001"} {
		if err := ValidateAmount(decimal.RequireFromString(s)); err == nil {
			t.Errorf("ValidateAmount(%q) = nil, want error", s)
		}
	}
}
