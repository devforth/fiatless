package repositories_test

import (
	"errors"
	"testing"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// GET /payouts knows a merchant's payouts only: a sweep or a gas top-up is an internal move. Its external_id cannot
// name one either (ck_withdrawals_kind_shape, TestAWithdrawalsKindDecidesItsColumns).
func TestAMerchantReadsOnlyItsPayouts(t *testing.T) {
	t.Parallel()
	f := testutil.SeedKindFixture(t)
	topUp, sweep, err := f.InsertPair(f.Wallet, f.Address)
	if err != nil {
		t.Fatal(err)
	}
	payout := f.MustInsert(t, f.Payout())
	store := repositoriestest.NewExternalStore(t, f.DB)
	if record, err := store.GetWithdrawal(t.Context(), payout); err != nil || record.ID != payout {
		t.Fatalf("control: GET /payouts of the payout answered %+v, %v", record, err)
	}
	for name, id := range map[string]uuid.UUID{"sweep": sweep, "gas top-up": topUp} {
		if record, err := store.GetWithdrawal(t.Context(), id); !errors.Is(err, repositories.ErrExternalAPINotFound) {
			t.Errorf("GET /payouts of the %s answered %+v, %v; want not found", name, record, err)
		}
	}
}
