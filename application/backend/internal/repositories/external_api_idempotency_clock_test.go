package repositories_test

import (
	"context"
	"testing"
	"time"

	"fiatless/internal/ledger"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// The process clock must not decide when an idempotency key expires: the
// database stamps expires_at from its own clock and reaps by it
// (loadIdempotency: expires_at <= clock_timestamp()). A caller whose clock is
// three days slow or fast gets the same 24-hour key as everyone else, measured
// by clock_timestamp(): never reaped early, never accepted late.
func TestExternalAPIIdempotencyExpiryIsStampedByTheDatabaseClock(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := newExternalStore(t, db, fixture.NetworkID)

	for name, skew := range map[string]time.Duration{
		"process clock three days slow": -72 * time.Hour,
		"process clock three days fast": 72 * time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			key := "clock-" + uuid.NewString()
			claim := externalClaim(key)
			// What a caller stamping "now + 24h" on a skewed clock would send.
			claim.ExpiresAt = time.Now().UTC().Add(24*time.Hour + skew)
			params := repositories.CreateDepositWalletParams{
				NetworkID: fixture.NetworkID, ExternalID: "skew-" + key,
				AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "bootstrap-key",
			}
			first, err := store.CreateQueuedDepositWallet(
				context.Background(), defaultExternalProjectID, claim, params,
			)
			if err != nil {
				t.Fatalf("create wallet under a skewed caller clock: %v", err)
			}
			replay, err := store.CreateQueuedDepositWallet(
				context.Background(), defaultExternalProjectID, claim, params,
			)
			if err != nil || !replay.Replayed || replay.ResourceID != first.ResourceID {
				t.Fatalf("replay = %#v, %v", replay, err)
			}

			var row struct {
				NotEarly bool
				NotLate  bool
			}
			if err := db.Raw(`
				SELECT expires_at > clock_timestamp() + interval '24 hours' - interval '1 minute' AS not_early,
				       expires_at <= clock_timestamp() + interval '24 hours'                    AS not_late
				  FROM idempotency_keys
				 WHERE project_id = ? AND idempotency_key = ?
			`, defaultExternalProjectID, key).Scan(&row).Error; err != nil {
				t.Fatalf("read expiry against the database clock: %v", err)
			}
			if !row.NotEarly || !row.NotLate {
				t.Fatalf("expiry was not decided by the database clock: %+v", row)
			}
		})
	}
}
