package repositories_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm/clause"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// Codex A-02: idempotency keys were unique across calls, so a key that may only create addresses could take a
// payout's key first, and the payout answered 409. A key is now one call's.
func TestAnAddressKeyCannotTakeAPayoutsIdempotencyKey(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, testutil.RuntimeRoleDB(t, db), fixture.NetworkID)
	ctx := context.Background()
	claim := func(key, operation string) repositories.IdempotencyClaim {
		return repositories.IdempotencyClaim{Key: key, Operation: operation, RequestHash: sha256.Sum256([]byte(operation))}
	}
	payout := func(key string) (repositories.StoredCommandResponse, error) {
		return store.CreateQueuedWithdrawal(ctx, claim(key, "POST /api/v1/withdrawals"), repositories.CreateWithdrawalParams{
			ExternalID: testutil.NewExternalID(),
			AssetID:    fixture.AssetID, Amount: testutil.MustParseExactAmount("0.1"),
			DestinationAddress: externalBitcoinSignetP2WPKH,
			FeePolicy:          "normal", RequestedBy: "payout-service",
		})
	}

	squatted, err := store.CreateDepositWallet(ctx, claim("payout-8421", "POST /api/v1/wallets"),
		repositories.CreateDepositWalletParams{NetworkID: fixture.NetworkID, ExternalID: "squat-8421",
			AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "wallets-only"})
	if err != nil {
		t.Fatalf("premise: the address key's wallet: %v", err)
	}
	first, err := payout("payout-8421")
	if err != nil || first.Replayed || first.ResourceID == squatted.ResourceID {
		t.Fatalf("the payout behind a key an address call took = %+v, %v", first, err)
	}
	if retry, err := payout("payout-8421"); err != nil || !retry.Replayed || retry.ResourceID != first.ResourceID {
		t.Fatalf("the payout's retry = %+v, %v, want the first payout replayed", retry, err)
	}

	// An address call still in flight under the key: the payout completes its own claim and leaves that one alone.
	inFlight := models.IdempotencyKey{ID: uuid.New(), Key: "payout-8422", Operation: "POST /api/v1/wallets",
		RequestHash: bytes.Repeat([]byte{0x22}, 32), ExpiresAt: time.Now().UTC().Add(time.Hour)}
	if err := db.Omit(clause.Associations).Create(&inFlight).Error; err != nil {
		t.Fatal(err)
	}
	if second, err := payout("payout-8422"); err != nil || second.Replayed {
		t.Fatalf("the payout beside an address call in flight under its key = %+v, %v", second, err)
	}
	var inProgress bool
	if err := db.Raw(`SELECT response_status IS NULL FROM idempotency_keys WHERE id = ?`, inFlight.ID).
		Scan(&inProgress).Error; err != nil || !inProgress {
		t.Fatalf("the address call's claim has a response (%v), want it in flight still", err)
	}
}
