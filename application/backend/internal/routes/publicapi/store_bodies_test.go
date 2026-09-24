package publicapi

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"testing"

	bitcoinruntime "fiatless/internal/chainsync/bitcoin/runtime"
	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// The store builds the 202 bodies and computes waiting_reason, so only a real database can show them to the spec.
func TestStoreBuiltBodiesMatchTheSpec(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatalf("start postgres: %v", err)
	}
	t.Cleanup(cleanup)
	ctx := context.Background()
	owner := testutil.NewPostgresDB(t)
	network := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	if err := constants.InitDatabaseData(ctx, repositories.NewRepositories(owner)); err != nil {
		t.Fatalf("seed the network catalog: %v", err)
	}
	if err := provisioning.Seed(ctx, owner, []provisioning.Network{{
		BlockchainID: network, Namespace: bitcoinruntime.Namespace, Reference: bitcoinruntime.SignetReference,
		NativeDecimals: bitcoinruntime.NativeDecimals, RequiredConfirmations: 6,
		ProvisioningReason: "canonical Bitcoin provisioning", VerificationSource: "provisioning:bitcoin",
	}}, ""); err != nil {
		t.Fatalf("provision signet: %v", err)
	}
	var assetID string
	if err := owner.Raw(`SELECT id::text FROM chain_assets WHERE blockchain_id = ? AND asset_key = 'native'`, network).
		Scan(&assetID).Error; err != nil || assetID == "" {
		t.Fatalf("read the native asset: id=%q err=%v", assetID, err)
	}

	// The API runs as the runtime role, and so does a payout lane naming why a payout waits.
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, owner, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatalf("open runtime database: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := runtime.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	store, err := repositories.NewSQLExternalAPIStore(runtime, []uuid.UUID{network},
		map[uuid.UUID]string{network: "p2tr"},
		[]repositories.RuntimeAssetCapability{{
			NetworkID: network, Standard: models.AssetStandardNative, AllowlistRevision: 1,
			DepositEnabled: true, WithdrawalEnabled: true,
		}})
	if err != nil {
		t.Fatal(err)
	}
	handler := newTestHandler(store)

	create := func(operationID string, call apiHandler, path, key, body string) map[string]any {
		t.Helper()
		request := jsonRequest(http.MethodPost, path, body, true)
		request.Header.Set("Idempotency-Key", key)
		response := execute(t, call, withPublicAPIPrincipal(t, request))
		if response.Code != http.StatusAccepted {
			t.Fatalf("%s: status=%d body=%s", operationID, response.Code, response.Body.String())
		}
		assertMatchesSpec(t, operationID, response.Code, response.Body.Bytes())
		return decodeJSONDocument(t, response)
	}
	create("createWallet", handler.CreateWallet, "/api/v1/wallets", "signup-8842",
		fmt.Sprintf(`{"network_id":%q,"external_id":"8842","asset_ids":[%q]}`, network, assetID))
	payout := create("createWithdrawal", handler.CreateWithdrawal, "/api/v1/withdrawals", "payout-8842",
		fmt.Sprintf(`{"source":"treasury","asset_id":%q,"amount":"0.1","destination":{"address":%q},"fee_policy":"normal"}`,
			assetID, testBitcoinSignetP2WPKH))
	if payout["waiting_reason"] != nil {
		t.Fatalf("a new payout waits for %v", payout["waiting_reason"])
	}
	payoutID := uuid.MustParse(payout["id"].(string))

	waitingReason := func() any {
		t.Helper()
		request := pathRequest(http.MethodGet, "/api/v1/withdrawals/"+payoutID.String(), payoutID)
		response := execute(t, handler.GetWithdrawal, withPublicAPIPrincipal(t, request))
		if response.Code != http.StatusOK {
			t.Fatalf("getWithdrawal: status=%d body=%s", response.Code, response.Body.String())
		}
		assertMatchesSpec(t, "getWithdrawal", response.Code, response.Body.Bytes())
		document := decodeJSONDocument(t, response)
		if document["status"] != "queued" {
			t.Fatalf("payout status = %v, want queued", document["status"])
		}
		return document["waiting_reason"]
	}
	holdBack := func(code string) {
		t.Helper()
		result := runtime.Exec(`
			UPDATE withdrawals
			   SET last_error = ?, last_error_at = clock_timestamp(), updated_at = clock_timestamp()
			 WHERE id = ? AND status = 'queued'`, code, payoutID)
		if result.Error != nil || result.RowsAffected != 1 {
			t.Fatalf("record %s: rows=%d err=%v", code, result.RowsAffected, result.Error)
		}
	}

	if reason := waitingReason(); reason != nil {
		t.Fatalf("an untouched payout waits for %v", reason)
	}
	for _, code := range []string{models.WithdrawalHeldBackReserve, models.WithdrawalHeldBackRentExempt, models.WithdrawalHeldBackFunds} {
		holdBack(code)
		if reason := waitingReason(); reason != string(models.WithdrawalWaitingTreasuryUnderfunded) {
			t.Fatalf("a payout held back as %s waits for %v, want treasury_underfunded", code, reason)
		}
	}
	holdBack("signing_failed")
	if reason := waitingReason(); reason != nil {
		t.Fatalf("a payout retried after signing_failed waits for %v, want null", reason)
	}
}

// Only a queued payout waits; one the reorg overlay covers reads reconciliation_required instead.
func TestOnlyAQueuedPayoutWaitsOnTheTreasury(t *testing.T) {
	held := models.WithdrawalHeldBackFunds
	other := "node_unavailable"
	for _, tc := range []struct {
		status    string
		lastError *string
		want      *models.WithdrawalWaitingReason
	}{
		{"queued", &held, publicAPIPtr(models.WithdrawalWaitingTreasuryUnderfunded)},
		{"queued", &other, nil},
		{"queued", nil, nil},
		{"signing", &held, nil},
		{"reconciliation_required", &held, nil},
	} {
		got := models.WithdrawalWaitingReasonFor(tc.status, tc.lastError)
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(tc.want)
		lastErrorJSON, _ := json.Marshal(tc.lastError)
		if string(gotJSON) != string(wantJSON) {
			t.Errorf("status %s, last_error %s: waiting_reason %s, want %s", tc.status, lastErrorJSON, gotJSON, wantJSON)
		}
	}
}
