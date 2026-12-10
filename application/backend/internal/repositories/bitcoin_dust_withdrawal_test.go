package repositories_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// No node relays an output below its script's dust limit, so such a payout is refused before anything is stored.
func TestABitcoinPayoutBelowItsDestinationsDustLimitIsRefusedAtCreation(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	create := func(destination string, sats int) error {
		_, err := store.CreateQueuedWithdrawal(context.Background(), repositoriestest.ExternalClaim("dust-"+uuid.NewString()),
			repositories.CreateWithdrawalParams{
				ExternalID: testutil.NewExternalID(),
				AssetID:    fixture.AssetID, Amount: testutil.MustParseExactAmount(fmt.Sprintf("0.%08d", sats)),
				DestinationAddress: destination,
				FeePolicy:          "normal", RequestedBy: "bootstrap-key",
			})
		return err
	}
	accepted := 0
	for kind, destination := range map[string]struct {
		address string
		limit   int
	}{
		"p2pkh":  {"mipcBbFg9gMiCh81Kj8tqqdgoZub1ZJRfn", 546},
		"p2sh":   {"2MzQwSSnBHWHqSAqtTVQ6v47XtaisrJa1Vc", 540},
		"p2wpkh": {externalBitcoinSignetP2WPKH, 294},
		"p2wsh":  {otherSignetAddress, 330},
		"p2tr":   {"tb1pqqqqp399et2xygdj5xreqhjjvcmzhxw4aywxecjdzew6hylgvsesf3hn0c", 330},
	} {
		if err := create(destination.address, destination.limit-1); !errors.Is(err, repositories.ErrAmountBelowDust) {
			t.Errorf("%s: %d sat = %v, want the dust refusal", kind, destination.limit-1, err)
		}
		if err := create(destination.address, destination.limit); err != nil {
			t.Errorf("%s: %d sat, the dust limit itself, = %v", kind, destination.limit, err)
		} else {
			accepted++
		}
	}
	var stored int64
	if err := db.Table("withdrawals").Count(&stored).Error; err != nil || stored != int64(accepted) {
		t.Fatalf("%d payouts stored (%v), want only the %d at their dust limit", stored, err, accepted)
	}
}
