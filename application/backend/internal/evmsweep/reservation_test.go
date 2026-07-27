package evmsweep

import (
	"errors"
	"testing"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/ledger"

	"github.com/jackc/pgx/v5/pgconn"
)

func TestReservationDisplayAmountUsesConfiguredDecimals(t *testing.T) {
	for _, test := range []struct {
		name     string
		atomic   string
		decimals int
		want     string
	}{
		{name: "zero decimals", atomic: "42", decimals: 0, want: "42"},
		{name: "six decimals", atomic: "42", decimals: 6, want: "0.000042"},
		{name: "eight decimals", atomic: "123456789", decimals: 8, want: "1.23456789"},
		{name: "eighteen decimals", atomic: "42", decimals: 18, want: "0.000000000000000042"},
	} {
		t.Run(test.name, func(t *testing.T) {
			amount, err := reservationDisplayAmount(
				ledger.MustParseExactAmount(test.atomic),
				test.decimals,
			)
			if err != nil || amount.String() != test.want {
				t.Fatalf("display amount = %s, %v; want %s", amount.String(), err, test.want)
			}
		})
	}
}

func TestNormalizeReservationErrorKeepsStablePublicErrors(t *testing.T) {
	for _, test := range []struct {
		name string
		err  error
		want error
	}{
		{
			name: "native planner conflict",
			err:  ErrNativePlanConflict,
			want: ErrReservationConflict,
		},
		{
			name: "ERC-20 planner conflict",
			err:  ErrERC20PlanConflict,
			want: ErrReservationConflict,
		},
		{
			name: "database uniqueness conflict",
			err:  &pgconn.PgError{Code: "23505", Message: "duplicate reservation token"},
			want: ErrReservationConflict,
		},
		{
			name: "shared solvency",
			err: &pgconn.PgError{
				Code:    "23514",
				Message: "insufficient confirmed project asset balance for reservation",
			},
			want: evmoutbound.ErrInsufficientBalance,
		},
		{
			name: "no eligible planning item",
			err:  ErrNoNativePlanItem,
			want: ErrNoReservablePlan,
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if got := normalizeReservationError(test.err); !errors.Is(got, test.want) {
				t.Fatalf("normalized error = %T %v; want errors.Is(_, %v)", got, got, test.want)
			}
		})
	}
}
