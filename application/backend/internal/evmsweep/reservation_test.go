package evmsweep

import (
	"errors"
	"testing"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/outbound"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgconn"
)

func TestReservationDisplayAmountUsesConfiguredDecimals(t *testing.T) {
	t.Parallel()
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
	t.Parallel()
	unnamedShortage := &pgconn.PgError{
		Code: "23514", Message: "insufficient confirmed project asset balance for reservation",
	}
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
			name: "shared solvency, by the guard's name whatever its message says",
			err: &pgconn.PgError{
				Code: "23514", Message: "a reworded refusal", ConstraintName: outbound.PostedBalanceConstraint,
			},
			want: evmoutbound.ErrInsufficientBalance,
		},
		{
			name: "the guard's message without its name is no shortage",
			err:  unnamedShortage,
			want: unnamedShortage,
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

// Every ReserveLatest*NativePlan entrypoint must return an identifiable refusal, not the empty-queue result.
func TestCollapsedNativeReservationRefusesAnInvalidNetwork(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	store := &Store{db: db}
	// A valid request, so only the zero-value network can cause a refusal.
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

// Every family's horizon arm refuses by one name: a reworded message still parks the leg as expiry_proof_refused.
func TestTheLegGuardsExpiryRefusalIsReadByItsName(t *testing.T) {
	t.Parallel()
	named := &pgconn.PgError{Code: "55000", Message: "reworded", ConstraintName: expiryPassedConstraint}
	unnamed := &pgconn.PgError{Code: "55000",
		Message: "a sweep intent whose expiration the scanner has not passed cannot be terminalized unsent"}
	if !expiryProofRefused(named) || expiryProofRefused(unnamed) ||
		expiryProofRefused(&pgconn.PgError{Code: "23514", ConstraintName: expiryPassedConstraint}) {
		t.Fatalf("named %t, unnamed %t; want only the guard's name under 55000 read as the refusal",
			expiryProofRefused(named), expiryProofRefused(unnamed))
	}
}
