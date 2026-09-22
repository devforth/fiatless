package testutil

import "fiatless/internal/ledger"

func MustParseExactAmount(value string) ledger.ExactAmount {
	amount, err := ledger.ParseExactAmount(value)
	if err != nil {
		panic(err)
	}
	return amount
}
