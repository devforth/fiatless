package rates

import (
	"context"
	"errors"
	"fmt"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// A coin's USD price on db (a payout create's transaction) while fresh under policy, as a confirmation keeps one; nil
// when it is not fresh or the coin has none. A payout's approval prices the payout with it.
func FreshUSDPrices(policy Policy) func(context.Context, *gorm.DB, string) (*decimal.Decimal, error) {
	return func(ctx context.Context, db *gorm.DB, coinCode string) (*decimal.Decimal, error) {
		store, err := NewStore(db)
		if err != nil {
			return nil, err
		}
		quoted, err := store.List(ctx, []string{coinCode}, policy)
		switch {
		case errors.Is(err, ErrUnknownCoin):
			return nil, nil
		case err != nil:
			return nil, fmt.Errorf("read the USD rate of %s: %w", coinCode, err)
		case len(quoted) != 1 || quoted[0].Status != "fresh" || quoted[0].Price == nil:
			return nil, nil
		}
		return quoted[0].Price, nil
	}
}
