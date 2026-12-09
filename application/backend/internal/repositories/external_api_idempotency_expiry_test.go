package repositories_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

func TestExternalAPIIdempotencyReuseStartsAtDatabaseExpiry(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	key := "wallet-expiry-" + uuid.NewString()
	firstClaim := repositoriestest.ExternalClaim(key)
	firstParams := repositories.CreateDepositWalletParams{
		NetworkID: fixture.NetworkID, ExternalID: "before-expiry",
		AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "bootstrap-key",
	}

	first, err := store.CreateDepositWallet(
		context.Background(), firstClaim, firstParams,
	)
	if err != nil {
		t.Fatalf("create first wallet: %v", err)
	}
	replay, err := store.CreateDepositWallet(
		context.Background(), firstClaim, firstParams,
	)
	if err != nil || !replay.Replayed || replay.ResourceID != first.ResourceID {
		t.Fatalf("pre-expiry replay = %#v, %v", replay, err)
	}

	secondClaim := firstClaim
	secondClaim.RequestHash = sha256.Sum256([]byte("wallet generation two"))
	secondClaim.ExpiresAt = time.Now().UTC().Add(24 * time.Hour)
	secondParams := firstParams
	secondParams.ExternalID = "after-expiry"
	if _, err := store.CreateDepositWallet(
		context.Background(), secondClaim, secondParams,
	); !errors.Is(err, repositories.ErrIdempotencyConflict) {
		t.Fatalf("pre-expiry conflicting request error = %v", err)
	}

	var oldBefore models.DepositWallet
	if err := db.First(&oldBefore, "id = ?", first.ResourceID).Error; err != nil {
		t.Fatalf("load old wallet before expiry: %v", err)
	}
	if err := db.Exec(`
		UPDATE idempotency_keys
		   SET expires_at = clock_timestamp()
		 WHERE idempotency_key = ?
	`, key).Error; err != nil {
		t.Fatalf("set exact database expiry: %v", err)
	}
	var expired bool
	if err := db.Raw(`
		SELECT expires_at <= clock_timestamp()
		  FROM idempotency_keys
		 WHERE idempotency_key = ?
	`, key).Scan(&expired).Error; err != nil {
		t.Fatalf("read database expiry boundary: %v", err)
	}
	if !expired {
		t.Fatal("database did not place the key at or after its exact expiry boundary")
	}

	second, err := store.CreateDepositWallet(
		context.Background(), secondClaim, secondParams,
	)
	if err != nil {
		t.Fatalf("reuse key at database expiry: %v", err)
	}
	if second.Replayed || second.ResourceID == first.ResourceID {
		t.Fatalf("post-expiry response = %#v, first resource = %s", second, first.ResourceID)
	}

	var oldAfter models.DepositWallet
	if err := db.First(&oldAfter, "id = ?", first.ResourceID).Error; err != nil {
		t.Fatalf("load old wallet after reuse: %v", err)
	}
	if oldAfter.ExternalID != oldBefore.ExternalID ||
		oldAfter.Status != oldBefore.Status ||
		!oldAfter.CreatedAt.Equal(oldBefore.CreatedAt) ||
		!oldAfter.UpdatedAt.Equal(oldBefore.UpdatedAt) {
		t.Fatalf("post-expiry reuse mutated old wallet: before=%#v after=%#v", oldBefore, oldAfter)
	}

	var current models.IdempotencyKey
	if err := db.First(
		&current, "idempotency_key = ?", key,
	).Error; err != nil {
		t.Fatalf("load replacement claim: %v", err)
	}
	if current.ResourceID == nil || *current.ResourceID != second.ResourceID ||
		!bytes.Equal(current.RequestHash, secondClaim.RequestHash[:]) {
		t.Fatalf("replacement claim = %#v, want resource %s", current, second.ResourceID)
	}
	for table, want := range map[string]int64{
		"deposit_wallets":                 2,
		"deposit_wallet_requested_assets": 2,
		"idempotency_keys":                1,
		"outbox_events":                   0,
	} {
		var got int64
		if err := db.Table(table).Count(&got).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if got != want {
			t.Fatalf("%s rows = %d, want %d", table, got, want)
		}
	}
}

func TestExternalAPIIdempotencyExpiryReplacementRollsBackAtomically(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	key := "wallet-expiry-rollback-" + uuid.NewString()
	firstClaim := repositoriestest.ExternalClaim(key)
	firstParams := repositories.CreateDepositWalletParams{
		NetworkID: fixture.NetworkID, ExternalID: "rollback-old",
		AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "bootstrap-key",
	}
	first, err := store.CreateDepositWallet(
		context.Background(), firstClaim, firstParams,
	)
	if err != nil {
		t.Fatalf("create first wallet: %v", err)
	}
	if err := db.Exec(`
		UPDATE idempotency_keys
		   SET expires_at = clock_timestamp()
		 WHERE idempotency_key = ?
	`, key).Error; err != nil {
		t.Fatalf("expire first claim: %v", err)
	}
	var claimBefore models.IdempotencyKey
	if err := db.First(
		&claimBefore, "idempotency_key = ?", key,
	).Error; err != nil {
		t.Fatalf("load expired claim: %v", err)
	}

	failedClaim := firstClaim
	failedClaim.RequestHash = sha256.Sum256([]byte("replacement that must roll back"))
	failedClaim.ExpiresAt = time.Now().UTC().Add(24 * time.Hour)
	failedParams := firstParams
	failedParams.ExternalID = "rollback-invalid"
	failedParams.AssetIDs = []uuid.UUID{uuid.New()}
	if _, err := store.CreateDepositWallet(
		context.Background(), failedClaim, failedParams,
	); err == nil {
		t.Fatal("invalid replacement unexpectedly succeeded")
	}

	var claimAfter models.IdempotencyKey
	if err := db.First(
		&claimAfter, "idempotency_key = ?", key,
	).Error; err != nil {
		t.Fatalf("expired claim was not restored by rollback: %v", err)
	}
	if claimAfter.ID != claimBefore.ID ||
		claimAfter.ResourceID == nil || *claimAfter.ResourceID != first.ResourceID ||
		claimAfter.ResponseStatus == nil ||
		!claimAfter.ExpiresAt.Equal(claimBefore.ExpiresAt) ||
		!bytes.Equal(claimAfter.ResponseBody, claimBefore.ResponseBody) {
		t.Fatalf("rollback changed expired claim: before=%#v after=%#v", claimBefore, claimAfter)
	}
	for table, want := range map[string]int64{
		"deposit_wallets":  1,
		"idempotency_keys": 1,
		"outbox_events":    0,
	} {
		var got int64
		if err := db.Table(table).Count(&got).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if got != want {
			t.Fatalf("%s rows after rollback = %d, want %d", table, got, want)
		}
	}
}

func TestExternalAPIIdempotencyExpiryConcurrentRuntimeReuse(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	ownerStore := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)
	key := "wallet-expiry-runtime-" + uuid.NewString()
	firstClaim := repositoriestest.ExternalClaim(key)
	firstParams := repositories.CreateDepositWalletParams{
		NetworkID: fixture.NetworkID, ExternalID: "runtime-old",
		AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "bootstrap-key",
	}
	first, err := ownerStore.CreateDepositWallet(
		context.Background(), firstClaim, firstParams,
	)
	if err != nil {
		t.Fatalf("create first wallet: %v", err)
	}
	if err := db.Exec(`
		UPDATE idempotency_keys
		   SET expires_at = clock_timestamp()
		 WHERE idempotency_key = ?
	`, key).Error; err != nil {
		t.Fatalf("expire first claim: %v", err)
	}

	runtimeDB, err := gorm.Open(
		postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)),
		&gorm.Config{},
	)
	if err != nil {
		t.Fatalf("connect runtime role: %v", err)
	}
	sqlDB, err := runtimeDB.DB()
	if err != nil {
		t.Fatalf("open runtime role pool: %v", err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	var currentUser string
	if err := runtimeDB.Raw("SELECT current_user").Scan(&currentUser).Error; err != nil {
		t.Fatalf("read runtime database identity: %v", err)
	}
	if currentUser != testutil.PostgresRuntimeRole {
		t.Fatalf("database identity = %q, want %q", currentUser, testutil.PostgresRuntimeRole)
	}
	runtimeStore := repositoriestest.NewExternalStore(t, runtimeDB, fixture.NetworkID)

	secondClaim := firstClaim
	secondClaim.RequestHash = sha256.Sum256([]byte("concurrent runtime generation"))
	secondClaim.ExpiresAt = time.Now().UTC().Add(24 * time.Hour)
	secondParams := firstParams
	secondParams.ExternalID = "runtime-new"
	const callers = 12
	responses := make(chan repositories.StoredCommandResponse, callers)
	errs := make(chan error, callers)
	var wg sync.WaitGroup
	for range callers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			response, err := runtimeStore.CreateDepositWallet(
				context.Background(), secondClaim, secondParams,
			)
			responses <- response
			errs <- err
		}()
	}
	wg.Wait()
	close(responses)
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatalf("concurrent runtime replacement: %v", err)
		}
	}

	var secondResourceID uuid.UUID
	fresh := 0
	for response := range responses {
		if response.ResourceID == first.ResourceID {
			t.Fatalf("runtime replacement replayed expired resource %s", first.ResourceID)
		}
		if secondResourceID == uuid.Nil {
			secondResourceID = response.ResourceID
		} else if response.ResourceID != secondResourceID {
			t.Fatalf("runtime requests allocated %s and %s", secondResourceID, response.ResourceID)
		}
		if !response.Replayed {
			fresh++
		}
	}
	if fresh != 1 {
		t.Fatalf("fresh runtime replacements = %d, want 1", fresh)
	}
	for table, want := range map[string]int64{
		"deposit_wallets":  2,
		"idempotency_keys": 1,
		"outbox_events":    0,
	} {
		var got int64
		if err := db.Table(table).Count(&got).Error; err != nil {
			t.Fatalf("count %s: %v", table, err)
		}
		if got != want {
			t.Fatalf("%s rows = %d, want %d", table, got, want)
		}
	}
}
