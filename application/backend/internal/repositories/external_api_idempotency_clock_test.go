package repositories_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// A host clock ahead of the database would drag every later event of the address or payout to its time.
func TestANewAddressAndPayoutAreStampedByTheDatabaseClock(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	outer := testutil.RuntimeRoleDB(t, db).Begin()
	defer outer.Rollback()
	var started time.Time
	if err := outer.Raw("SELECT CURRENT_TIMESTAMP").Scan(&started).Error; err != nil {
		t.Fatal(err)
	}
	// The process clock moves on; the transaction's database time does not.
	testutil.MustExec(t, outer, "SELECT pg_sleep(0.05)")

	store := repositoriestest.NewExternalStore(t, outer, fixture.NetworkID)
	key := uuid.NewString()
	wallet, err := store.CreateDepositWallet(context.Background(), repositoriestest.ExternalClaim("clock-wallet-"+key),
		repositories.CreateDepositWalletParams{
			NetworkID: fixture.NetworkID, ExternalID: "clock-" + key,
			AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "bootstrap-key",
		})
	if err != nil {
		t.Fatalf("create wallet: %v", err)
	}
	payout, err := store.CreateQueuedWithdrawal(context.Background(), repositoriestest.ExternalClaim("clock-payout-"+key),
		repositories.CreateWithdrawalParams{
			ExternalID: testutil.NewExternalID(),
			AssetID:    fixture.AssetID, Amount: testutil.MustParseExactAmount("0.1"),
			DestinationAddress: externalBitcoinSignetP2WPKH,
			FeePolicy:          "normal", RequestedBy: "bootstrap-key",
		})
	if err != nil {
		t.Fatalf("create payout: %v", err)
	}
	if err := outer.Commit().Error; err != nil {
		t.Fatalf("commit: %v", err)
	}

	var stamps []struct {
		Name string    `gorm:"column:name"`
		At   time.Time `gorm:"column:at"`
	}
	walletID, payoutID := wallet.ResourceID, payout.ResourceID
	if err := db.Raw(`
		SELECT 'wallet created_at' AS name, created_at AS at FROM deposit_wallets WHERE id = @wallet
		UNION ALL SELECT 'wallet updated_at', updated_at FROM deposit_wallets WHERE id = @wallet
		UNION ALL SELECT 'requested asset created_at', created_at
		            FROM deposit_wallet_requested_assets WHERE deposit_wallet_id = @wallet
		UNION ALL SELECT 'payout created_at', created_at FROM withdrawals WHERE id = @payout
		UNION ALL SELECT 'payout updated_at', updated_at FROM withdrawals WHERE id = @payout
		UNION ALL SELECT 'payout next_attempt_at', next_attempt_at FROM withdrawals WHERE id = @payout
		UNION ALL SELECT event_type || ' occurred_at', occurred_at
		            FROM outbox_events WHERE aggregate_id IN (@wallet_text, @payout_text)
	`, map[string]any{
		"wallet": walletID, "payout": payoutID,
		"wallet_text": walletID.String(), "payout_text": payoutID.String(),
	}).Scan(&stamps).Error; err != nil {
		t.Fatal(err)
	}
	if len(stamps) != 7 {
		t.Fatalf("read %d stamps, want 7: %+v", len(stamps), stamps)
	}
	for _, stamp := range stamps {
		if !stamp.At.Equal(started) {
			t.Errorf("%s = %s, want the database time %s", stamp.Name, stamp.At.UTC(), started.UTC())
		}
	}
	for name, body := range map[string][]byte{"wallet": wallet.Body, "payout": payout.Body} {
		var record struct {
			CreatedAt time.Time `json:"created_at"`
			UpdatedAt time.Time `json:"updated_at"`
		}
		if err := json.Unmarshal(body, &record); err != nil {
			t.Fatalf("decode the %s response: %v", name, err)
		}
		// A wallet answers no updated_at: nothing in it changes.
		if !record.CreatedAt.Equal(started) || (name == "payout" && !record.UpdatedAt.Equal(started)) {
			t.Errorf("%s response stamps %s/%s, want %s", name, record.CreatedAt.UTC(), record.UpdatedAt.UTC(), started.UTC())
		}
	}
}

func TestExternalAPIIdempotencyExpiryIsStampedByTheDatabaseClock(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	fixture := testutil.SeedExternalAssetFixture(t, db, "bitcoin", durablePtr(8), ledger.AmountModelAtomicInteger)
	store := repositoriestest.NewExternalStore(t, db, fixture.NetworkID)

	for name, skew := range map[string]time.Duration{
		"process clock three days slow": -72 * time.Hour,
		"process clock three days fast": 72 * time.Hour,
	} {
		t.Run(name, func(t *testing.T) {
			key := "clock-" + uuid.NewString()
			claim := repositoriestest.ExternalClaim(key)
			claim.ExpiresAt = time.Now().UTC().Add(24*time.Hour + skew)
			params := repositories.CreateDepositWalletParams{
				NetworkID: fixture.NetworkID, ExternalID: "skew-" + key,
				AssetIDs: []uuid.UUID{fixture.AssetID}, RequestedBy: "bootstrap-key",
			}
			first, err := store.CreateDepositWallet(
				context.Background(), claim, params,
			)
			if err != nil {
				t.Fatalf("create wallet under a skewed caller clock: %v", err)
			}
			replay, err := store.CreateDepositWallet(
				context.Background(), claim, params,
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
				 WHERE idempotency_key = ?
			`, key).Scan(&row).Error; err != nil {
				t.Fatalf("read expiry against the database clock: %v", err)
			}
			if !row.NotEarly || !row.NotLate {
				t.Fatalf("expiry was not decided by the database clock: %+v", row)
			}
		})
	}
}
