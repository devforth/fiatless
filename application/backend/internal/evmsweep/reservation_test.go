package evmsweep

import (
	"errors"
	"testing"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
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
				testutil.MustParseExactAmount(test.atomic),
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

// TestCollapsedNativeReservationRefusesAnInvalidNetwork covers the generic
// reserveLatestNativePlan body all four ReserveLatest{,Tron,Solana,XRPL}
// NativePlan entrypoints now share. Each one used to check its own network
// inline and return (zero, false, nil) on refusal -- identical to an empty
// queue. A caller had no way to ask "was this refused, or was there nothing
// to do" without parsing an error string.
//
// EVM joined last and is the reason this test names it: its old inline check
// returned a bare errors.New, so a refused EVM network was exactly the
// unidentifiable refusal the other three were collapsed to stop producing.
//
// It exercises the real, exported entrypoints rather than the unexported
// generic function directly: the collapse binds each chain's network into
// its own closures at the call site (see ReserveLatestTronNativePlan and
// its Solana/XRPL twins), so there is no way to hand the shared body a
// network of the wrong chain's type in the first place -- that mismatch is
// caught at compile time, not at run time.
func TestCollapsedNativeReservationRefusesAnInvalidNetwork(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	store := &Store{db: db}
	// The request is shaped validly so the ONLY reason any of these three
	// calls can fail is the zero-value network each one is given.
	request := ReservePlanRequest{
		ItemID:           uuid.New(),
		ObservationID:    uuid.New(),
		ReservationToken: uuid.New(),
		ReservedBy:       "test-suite",
	}

	t.Run("tron", func(t *testing.T) {
		_, found, err := store.ReserveLatestTronNativePlan(
			t.Context(), request, TronPlanningNetwork{},
		)
		if found {
			t.Fatal("an invalid Tron network produced a reservation")
		}
		if !errors.Is(err, ErrInvalidReservationNetwork) {
			t.Fatalf("got %v, want ErrInvalidReservationNetwork — a nil or "+
				"unidentified error here is the old behaviour, where a refused "+
				"network was indistinguishable from a lane with no work", err)
		}
	})
	t.Run("solana", func(t *testing.T) {
		_, found, err := store.ReserveLatestSolanaNativePlan(
			t.Context(), request, SolanaPlanningNetwork{},
		)
		if found {
			t.Fatal("an invalid Solana network produced a reservation")
		}
		if !errors.Is(err, ErrInvalidReservationNetwork) {
			t.Fatalf("got %v, want ErrInvalidReservationNetwork", err)
		}
	})
	t.Run("xrpl", func(t *testing.T) {
		_, found, err := store.ReserveLatestXRPLNativePlan(
			t.Context(), request, XRPLPlanningNetwork{},
		)
		if found {
			t.Fatal("an invalid XRPL network produced a reservation")
		}
		if !errors.Is(err, ErrInvalidReservationNetwork) {
			t.Fatalf("got %v, want ErrInvalidReservationNetwork", err)
		}
	})
	t.Run("evm", func(t *testing.T) {
		_, found, err := store.ReserveLatestNativePlan(
			t.Context(), request, NativePlanningNetwork{},
		)
		if found {
			t.Fatal("an invalid EVM network produced a reservation")
		}
		if !errors.Is(err, ErrInvalidReservationNetwork) {
			t.Fatalf("got %v, want ErrInvalidReservationNetwork", err)
		}
	})
}
