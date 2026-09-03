package testutil

import "fiatless/internal/ledger"

// MustParseExactAmount panics on a malformed literal; it exists for test
// fixtures, which is why it lives here rather than in the ledger package.
func MustParseExactAmount(value string) ledger.ExactAmount {
	amount, err := ledger.ParseExactAmount(value)
	if err != nil {
		panic(err)
	}
	return amount
}
