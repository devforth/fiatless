package historybackfill_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"fiatless/internal/assets"
	"fiatless/internal/historybackfill"
	"fiatless/internal/ledger"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
)

// TestARetryablePoisonCannotStarveTheEnrollmentQueue covers the half of the
// starvation clause the suite did not reach (R1).
//
// TestOnePoisonedWalletCannotStarveTheEnrollmentQueue uses a NON-retryable
// poison, which leaves the pending set on its very first failure. That is the
// easy case: after one pass the queue is clean whatever the scan does with it.
// TestATransientEnrollmentFailureIsBoundedNotImmediatelyTerminal does use a
// retryable reason, but a network-wide one — a stale live checkpoint fails
// EVERY wallet, so there are no later wallets left to starve.
//
// The dangerous shape is neither: a PER-WALLET retryable failure, which keeps
// its wallet in the pending set pass after pass. If the scan stopped at the
// first error, or spent its limit on the same head-of-line row each time, that
// one wallet would hold up every wallet behind it for the whole attempt budget
// — and on a busy deployment new wallets keep arriving behind it.
//
// history_allowlist_not_scanner_ready is exactly that reason: the wallet asked
// for an asset revision the live scanner has not activated, which is a property
// of the wallet, is retryable because the scanner can catch up, and persists
// until it does.
func TestARetryablePoisonCannotStarveTheEnrollmentQueue(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	ctx := context.Background()
	base := time.Now().UTC().Add(-time.Hour)

	// Oldest, so it sits at the head of a created_at-ordered scan. It requests an
	// asset admitted at revision 2 while the live checkpoint is still at revision
	// 1 — the wallet is valid, the asset is valid, and the scanner simply has not
	// activated that revision yet.
	//
	// Seeded with no requested asset and given one here, because
	// seedWallet's asset is registered at revision 1 and the database refuses a
	// requested revision that does not match its asset's.
	poisoned := fixture.seedWallet(t, "poisoned-retryable", base, 0)
	requestRevisionTwoAsset(t, fixture, poisoned)
	healthy := []uuid.UUID{
		fixture.seedWallet(t, "healthy-a", base.Add(time.Second), 1),
		fixture.seedWallet(t, "healthy-b", base.Add(2*time.Second), 1),
	}

	enqueuer := fixture.enqueuer(t)
	result, err := enqueuer.EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5)
	if err == nil || !strings.Contains(err.Error(), "history_allowlist_not_scanner_ready") {
		t.Fatalf("first pass error = %v, want the poisoned wallet's retryable reason", err)
	}
	if result.Processed != len(healthy) {
		t.Fatalf("first pass processed %d wallets, want %d: the head-of-line "+
			"retryable failure starved the wallets behind it",
			result.Processed, len(healthy))
	}
	for index, walletID := range healthy {
		if state := fixture.state(t, walletID); state.Jobs == 0 {
			t.Fatalf("healthy wallet %d was not enrolled on the first pass: %#v",
				index, state)
		}
	}
	// It really is the persistent kind: still pending, still in the queue.
	if state := fixture.state(t, poisoned); state.SyncStatus != "pending" || state.Attempts != 1 {
		t.Fatalf("poisoned wallet after one pass = %#v, want pending with 1 attempt "+
			"— a wallet that left the pending set would not test starvation", state)
	}

	// A wallet that ARRIVES while the poison persists must also get through. This
	// is the case a busy deployment actually lives in, and the one a scan that
	// spends its limit on the same head-of-line row would fail.
	latecomer := fixture.seedWallet(t, "latecomer", base.Add(3*time.Second), 1)
	second, err := enqueuer.EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5)
	if err == nil || !strings.Contains(err.Error(), "history_allowlist_not_scanner_ready") {
		t.Fatalf("second pass error = %v, want the poison to still be reported", err)
	}
	if second.Processed != 1 {
		t.Fatalf("second pass processed %d wallets, want 1: a wallet queued behind "+
			"an unresolved retryable poison was not enrolled", second.Processed)
	}
	if state := fixture.state(t, latecomer); state.Jobs == 0 {
		t.Fatalf("the latecomer was never enrolled: %#v", state)
	}

	// Spend the rest of the budget. The poisoned wallet must become operable
	// rather than sitting at 'pending' forever, which no scan would report.
	for pass := 3; pass <= historybackfill.DefaultEnrollmentMaxAttempts; pass++ {
		if _, err := enqueuer.EnqueueExistingWallets(
			ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5); err == nil {
			t.Fatalf("pass %d silently accepted a wallet it cannot enroll", pass)
		}
	}
	state := fixture.state(t, poisoned)
	if state.SyncStatus != "failed" {
		t.Fatalf("the poisoned wallet is %q after its whole budget, want failed: "+
			"a wallet left at pending with a spent budget is invisible to every "+
			"operator view", state.SyncStatus)
	}
	if state.FailureCode == nil || *state.FailureCode != "history_allowlist_not_scanner_ready" {
		t.Fatalf("poisoned wallet failure code = %v, want the reason an operator "+
			"has to act on", state.FailureCode)
	}
	if state.Jobs != 0 {
		t.Fatalf("the poisoned wallet created %d jobs despite never enrolling", state.Jobs)
	}

	// And the queue it never blocked is clean: nothing pending, no error.
	final, err := enqueuer.EnqueueExistingWallets(
		ctx, fixture.db, []uuid.UUID{fixture.blockchainID}, 5)
	if err != nil || final.Processed != 0 || final.Remaining != 0 {
		t.Fatalf("final pass = %#v, %v; want an empty, healthy queue", final, err)
	}
}

// requestRevisionTwoAsset admits a second asset at allowlist revision 2 and
// requests it for one wallet.
//
// The live checkpoint the fixture seeds stays at revision 1, which is what
// makes this wallet — and only this wallet — fail with the retryable
// history_allowlist_not_scanner_ready. Writing the requested row at revision 2
// against an asset registered at revision 1 is refused by the database
// ("requested deposit asset allowlist revision is stale"), so the asset itself
// has to be admitted at 2.
func requestRevisionTwoAsset(t *testing.T, fixture *enrollmentFixture, walletID uuid.UUID) {
	t.Helper()
	canonical, err := assets.NewEVMERC20("0x00000000000000000000000000000000000000AD")
	if err != nil {
		t.Fatalf("build the canonical identity: %v", err)
	}
	decimals := 6
	assetID := uuid.New()
	mustCreate(t, fixture.db, &models.CanonicalAsset{
		ID: assetID, CoinID: fixture.coinID, BlockchainID: fixture.blockchainID,
		AssetKey: string(canonical.Key()), Standard: models.AssetStandardEVMERC20,
		AmountModel: ledger.AmountModelAtomicInteger, Decimals: &decimals,
		Identity:           datatypes.JSON(canonical.IdentityJSON()),
		RegisteredRevision: 2,
	})
	verifiedPosition := int64(1)
	mustCreate(t, fixture.db, &models.ChainAssetState{
		ChainAssetID: assetID, BlockchainID: fixture.blockchainID,
		State: models.ChainAssetStateActive, DepositEnabled: true,
		WithdrawEnabled: true, SweepEnabled: true, AllowlistRevision: 2,
		VerifiedPosition: &verifiedPosition,
		Verification:     datatypes.JSON([]byte(`{"test":true}`)),
	})
	mustCreate(t, fixture.db, &models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: fixture.blockchainID,
		ChainAssetID: assetID, AllowlistRevision: 2, CreatedAt: time.Now().UTC(),
	})
}
