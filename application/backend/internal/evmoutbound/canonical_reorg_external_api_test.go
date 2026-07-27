package evmoutbound

import (
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/repositories"

	"github.com/google/uuid"
)

func TestCanonicalReorgExternalAPIOverlayFailsClosedUntilResolution(t *testing.T) {
	fixture := seedCanonicalSettlementFixture(
		t, models.ChainTransactionStateConfirmed, true, true, true, testSignerAddress,
	)
	settled, err := fixture.broadcast.store.ProcessNextCanonicalWithdrawal(t.Context(), "api-reorg-settlement")
	if err != nil || !settled.Settled || settled.Status != models.WithdrawalStatusConfirmed {
		t.Fatalf("settle API reorg fixture: result=%+v err=%v", settled, err)
	}
	reverseCanonicalOutbound(t, fixture, "api-reorg-projector")

	networkID := fixture.transaction.BlockchainID
	store, err := repositories.NewSQLExternalAPIStore(
		fixture.broadcast.db,
		[]uuid.UUID{networkID},
		map[uuid.UUID]string{networkID: "evm_hex"},
		nil,
	)
	if err != nil {
		t.Fatal(err)
	}

	withdrawal, err := store.GetWithdrawal(t.Context(), testProjectID, settled.WithdrawalID)
	if err != nil {
		t.Fatal(err)
	}
	assertExternalReorgWithdrawalStatus(
		t, withdrawal, "reconciliation_required", models.WithdrawalStatusConfirmed,
	)

	walletID := seedCanonicalReorgExternalAPIWallet(t, fixture, withdrawal.AssetID)
	balances, err := store.GetDepositWalletBalances(t.Context(), testProjectID, walletID)
	if err != nil {
		t.Fatal(err)
	}
	principal := externalReorgBalanceForAsset(t, balances, withdrawal.AssetID)
	if principal.Confirmed.String() != "100" || principal.Held.String() != "0" ||
		principal.Available.String() != "0" || principal.Spendable {
		t.Fatalf("unresolved reorg principal balance = %#v", principal)
	}

	now := databaseTime(t, fixture.broadcast.db)
	result := fixture.broadcast.db.Table("outbound_canonical_reorg_cases").
		Where("withdrawal_id = ? AND status = 'open'", settled.WithdrawalID).
		Updates(map[string]any{
			"status": "operator_attention", "operator_attention_at": now, "updated_at": now,
		})
	if result.Error != nil || result.RowsAffected != 1 {
		t.Fatalf("escalate reorg case: rows=%d err=%v", result.RowsAffected, result.Error)
	}
	withdrawal, err = store.GetWithdrawal(t.Context(), testProjectID, settled.WithdrawalID)
	if err != nil {
		t.Fatal(err)
	}
	assertExternalReorgWithdrawalStatus(
		t, withdrawal, "operator_attention", models.WithdrawalStatusConfirmed,
	)

	unsafeAt := databaseTime(t, fixture.broadcast.db)
	if err := fixture.broadcast.db.Exec(`
		UPDATE outbound_canonical_reorg_cases
		   SET status = 'resolved', resolved_at = ?, updated_at = ?
		 WHERE withdrawal_id = ? AND status = 'operator_attention'
	`, unsafeAt, unsafeAt, settled.WithdrawalID).Error; err == nil {
		t.Fatal("operator-attention canonical reorg case was resolved without reappearance proof")
	}
	if err := fixture.broadcast.db.Exec(`
		UPDATE project_asset_accounts account
		   SET status = 'active', status_reason_code = NULL,
		       lock_version = lock_version + 1, updated_at = ?
		 WHERE account.id IN (
		       SELECT fence.project_asset_account_id
		         FROM outbound_canonical_reorg_account_fences fence
		         JOIN outbound_canonical_reorg_cases reorg_case
		           ON reorg_case.id = fence.case_id
		        WHERE reorg_case.withdrawal_id = ?
		   )
		   AND account.status = 'frozen'
	`, unsafeAt, settled.WithdrawalID).Error; err == nil {
		t.Fatal("operator-attention canonical reorg accounts were manually unfrozen")
	}

	withdrawal, err = store.GetWithdrawal(t.Context(), testProjectID, settled.WithdrawalID)
	if err != nil {
		t.Fatal(err)
	}
	assertExternalReorgWithdrawalStatus(
		t, withdrawal, "operator_attention", models.WithdrawalStatusConfirmed,
	)
	balances, err = store.GetDepositWalletBalances(t.Context(), testProjectID, walletID)
	if err != nil {
		t.Fatal(err)
	}
	principal = externalReorgBalanceForAsset(t, balances, withdrawal.AssetID)
	if principal.Available.String() != "0" || principal.Spendable {
		t.Fatalf("operator-attention reorg principal balance = %#v", principal)
	}
}

func seedCanonicalReorgExternalAPIWallet(
	t *testing.T,
	fixture canonicalSettlementFixture,
	assetID uuid.UUID,
) uuid.UUID {
	t.Helper()
	now := databaseTime(t, fixture.broadcast.db)
	walletID := uuid.New()
	createModel(t, fixture.broadcast.db, &models.DepositWallet{
		ID: walletID, ProjectID: testProjectID, BlockchainID: fixture.transaction.BlockchainID,
		ExternalID: "canonical-reorg-api", RequestedAddressType: "evm_hex",
		Status: models.DepositWalletStatusQueued, HistorySyncStatus: models.DepositHistorySyncStatusPending,
		MaxAttempts: 10, NextAttemptAt: &now, RequestedBy: "canonical-reorg-api-test",
		CreatedAt: now, UpdatedAt: now,
	})
	createModel(t, fixture.broadcast.db, &models.DepositWalletRequestedAsset{
		DepositWalletID: walletID, BlockchainID: fixture.transaction.BlockchainID,
		ChainAssetID: assetID, AllowlistRevision: 1, CreatedAt: now,
	})
	return walletID
}

func externalReorgBalanceForAsset(
	t *testing.T,
	balances []repositories.ExternalWalletBalanceRecord,
	assetID uuid.UUID,
) repositories.ExternalWalletBalanceRecord {
	t.Helper()
	for _, balance := range balances {
		if balance.ChainAssetID == assetID {
			return balance
		}
	}
	t.Fatalf("asset %s absent from balances: %#v", assetID, balances)
	return repositories.ExternalWalletBalanceRecord{}
}

func assertExternalReorgWithdrawalStatus(
	t *testing.T,
	withdrawal *repositories.WithdrawalRecord,
	effective string,
	persisted models.WithdrawalStatus,
) {
	t.Helper()
	if withdrawal.Status != persisted || withdrawal.LastSettledStatus != persisted ||
		withdrawal.EffectiveStatus != effective {
		t.Fatalf("external reorg withdrawal status = persisted:%s last:%s effective:%s",
			withdrawal.Status, withdrawal.LastSettledStatus, withdrawal.EffectiveStatus)
	}
}
