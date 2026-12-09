package evmoutbound

import (
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

func TestCanonicalReorgExternalAPIOverlayFailsClosedUntilResolution(t *testing.T) {
	t.Parallel()
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress,
	)
	settled, err := fixture.broadcast.store.processNextCanonicalWithdrawalAllNetworks(t.Context(), "api-reorg-settlement")
	if err != nil || !settled.Settled || settled.Status != models.WithdrawalStatusConfirmed {
		t.Fatalf("settle API reorg fixture: result=%+v err=%v", settled, err)
	}
	reverseCanonicalOutbound(t, fixture, "api-reorg-projector")

	networkID := fixture.transaction.BlockchainID
	store, err := repositories.NewSQLExternalAPIStore(
		fixture.broadcast.db,
		[]uuid.UUID{networkID},
		nil,
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	withdrawal, err := store.GetWithdrawal(t.Context(), settled.WithdrawalID)
	if err != nil {
		t.Fatal(err)
	}
	assertExternalReorgWithdrawalStatus(
		t, withdrawal, "reorged", models.WithdrawalStatusConfirmed,
	)

	seedCanonicalReorgExternalAPIWallet(t, fixture, withdrawal.AssetID)
	balances, err := store.GetLedgerBalances(t.Context(), networkID)
	if err != nil {
		t.Fatal(err)
	}
	principal := externalReorgBalanceForAsset(t, balances, withdrawal.AssetID)
	if principal.Confirmed.String() != "100" || principal.Held.String() != "0" ||
		principal.Available.String() != "0" || principal.Spendable {
		t.Fatalf("unresolved reorg principal balance = %#v", principal)
	}

	unsafeAt := databaseTime(t, fixture.broadcast.db)
	if err := fixture.broadcast.db.Exec(`
		UPDATE outbound_canonical_reorg_cases
		   SET status = 'resolved', resolved_at = ?, updated_at = ?
		 WHERE withdrawal_id = ? AND status = 'open'
	`, unsafeAt, unsafeAt, settled.WithdrawalID).Error; err == nil {
		t.Fatal("an open canonical reorg case was resolved without reappearance proof")
	}
	if err := fixture.broadcast.db.Exec(`
		UPDATE ledger_accounts account
		   SET status = 'active', status_reason_code = NULL,
		       lock_version = lock_version + 1, updated_at = ?
		 WHERE account.id IN (
		       SELECT fence.ledger_account_id
		         FROM outbound_canonical_reorg_account_fences fence
		         JOIN outbound_canonical_reorg_cases reorg_case
		           ON reorg_case.id = fence.case_id
		        WHERE reorg_case.withdrawal_id = ?
		   )
		   AND account.status = 'frozen'
	`, unsafeAt, settled.WithdrawalID).Error; err == nil {
		t.Fatal("an open canonical reorg case's accounts were manually unfrozen")
	}

	withdrawal, err = store.GetWithdrawal(t.Context(), settled.WithdrawalID)
	if err != nil {
		t.Fatal(err)
	}
	assertExternalReorgWithdrawalStatus(
		t, withdrawal, "reorged", models.WithdrawalStatusConfirmed,
	)
	balances, err = store.GetLedgerBalances(t.Context(), networkID)
	if err != nil {
		t.Fatal(err)
	}
	principal = externalReorgBalanceForAsset(t, balances, withdrawal.AssetID)
	if principal.Available.String() != "0" || principal.Spendable {
		t.Fatalf("open reorg principal balance after the refused writes = %#v", principal)
	}
}

func seedCanonicalReorgExternalAPIWallet(
	t *testing.T,
	fixture canonicalSettlementFixture,
	assetID uuid.UUID,
) uuid.UUID {
	t.Helper()
	return testutil.SeedDepositWallet(t, fixture.broadcast.db, fixture.transaction.BlockchainID,
		"canonical-reorg-api", assetID)
}

func externalReorgBalanceForAsset(
	t *testing.T,
	balances []repositories.ExternalLedgerBalanceRecord,
	assetID uuid.UUID,
) repositories.ExternalLedgerBalanceRecord {
	t.Helper()
	for _, balance := range balances {
		if balance.ChainAssetID == assetID {
			return balance
		}
	}
	t.Fatalf("asset %s absent from balances: %#v", assetID, balances)
	return repositories.ExternalLedgerBalanceRecord{}
}

func assertExternalReorgWithdrawalStatus(
	t *testing.T,
	withdrawal *repositories.WithdrawalRecord,
	effective string,
	persisted models.WithdrawalStatus,
) {
	t.Helper()
	if withdrawal.Status != persisted || withdrawal.EffectiveStatus != effective {
		t.Fatalf("external reorg withdrawal status = persisted:%s effective:%s",
			withdrawal.Status, withdrawal.EffectiveStatus)
	}
}
