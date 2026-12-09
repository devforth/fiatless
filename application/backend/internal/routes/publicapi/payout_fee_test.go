package publicapi

import (
	"context"
	"errors"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/builtins"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/bitcoin/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

type recordingEstimator struct {
	fee       *big.Int
	err       error
	questions []outbound.FeeQuestion
}

func (e *recordingEstimator) EstimatePayoutFee(_ context.Context, question outbound.FeeQuestion) (*big.Int, error) {
	e.questions = append(e.questions, question)
	return e.fee, e.err
}

// PAYOUT-FEE-ESTIMATE: the New payout form's line, its lane's own dry run, and what the treasury needs for the payout;
// the estimate writes nothing, so it never changes what a payout's reservation holds.
func TestAPayoutFeeEstimateNamesTheFeeAndWhatTheTreasuryNeeds(t *testing.T) {
	ctx := context.Background()
	owner := testutil.NewPostgresDB(t)
	network := constants.GetBitcoinBlockchainID(models.BitcoinSignet)
	if err := builtins.Seed(ctx, repositories.NewRepositories(owner)); err != nil {
		t.Fatalf("seed the network catalog: %v", err)
	}
	if err := provisioning.Seed(ctx, owner, []provisioning.Network{{
		BlockchainID: network, Namespace: runtime.Namespace, Reference: runtime.SignetReference,
		NativeDecimals: runtime.NativeDecimals, RequiredConfirmations: 6,
		ProvisioningReason: "canonical Bitcoin provisioning", VerificationSource: "provisioning:bitcoin",
	}}, ""); err != nil {
		t.Fatalf("provision signet: %v", err)
	}
	var assetID string
	if err := owner.Raw(`SELECT id::text FROM chain_assets WHERE blockchain_id = ? AND asset_key = 'native'`, network).
		Scan(&assetID).Error; err != nil || assetID == "" {
		t.Fatalf("read the native asset: id=%q err=%v", assetID, err)
	}
	api, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, owner, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatalf("open runtime database: %v", err)
	}
	t.Cleanup(func() {
		if sqlDB, err := api.DB(); err == nil {
			_ = sqlDB.Close()
		}
	})
	ceiling := treasurycustody.PayoutCeiling{SatPerVByte: 10, FixedVBytes: 100, InputVBytes: 58, ChangeVBytes: 43}
	estimator := &recordingEstimator{fee: big.NewInt(1_500)}
	handler := NewPayoutFeeHandler(api,
		func() map[uuid.UUID]treasurycustody.PayoutCeiling {
			return map[uuid.UUID]treasurycustody.PayoutCeiling{network: ceiling}
		},
		func() map[uuid.UUID]outbound.FeeEstimator {
			return map[uuid.UUID]outbound.FeeEstimator{network: estimator}
		})
	ask := func(query url.Values) *httptest.ResponseRecorder {
		t.Helper()
		request := httptest.NewRequest(http.MethodGet, "/api/v1/admin/payouts/fee-estimate?"+query.Encode(), nil)
		return execute(t, handler.Estimate, withPublicAPIPrincipal(t, request))
	}
	valid := url.Values{"asset": {assetID}, "destination": {"TB1QW508D6QEJXTDG4Y5R3ZARVARY0C5XW7KXPJZSX"}, "amount": {"0.1"}}
	writes := func() int64 {
		var rows int64
		if err := owner.Raw(`SELECT (SELECT count(*) FROM withdrawals) + (SELECT count(*) FROM withdrawal_reservations)
			+ (SELECT count(*) FROM outbox_events)`).Scan(&rows).Error; err != nil {
			t.Fatal(err)
		}
		return rows
	}
	before := writes()

	response := ask(valid)
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	assertMatchesSpec(t, "estimatePayoutFee", response.Code, response.Body.Bytes())
	body := decodeJSONDocument(t, response)
	// 1,500 sat now; the gate holds 10 sat/vB over one coin and the change, 2,010 sat, beside the 0.1 BTC itself.
	if body["fee"] != "0.000015" || body["reserve"] != "0.0000201" || body["needs"] != "0.1000201" ||
		body["has"] != nil || body["payable"] != "0" || body["native_symbol"] != "BTC" || body["network_id"] != network.String() {
		t.Fatalf("the estimate = %v", body)
	}
	if len(estimator.questions) != 1 || estimator.questions[0].Destination != testBitcoinSignetP2WPKH ||
		estimator.questions[0].Amount.Cmp(big.NewInt(10_000_000)) != 0 || estimator.questions[0].Standard != models.AssetStandardNative ||
		estimator.questions[0].FeePolicy != models.WithdrawalFeePolicyNormal {
		t.Fatalf("the lane was asked %+v, want the canonical destination and 10000000 sat", estimator.questions)
	}
	if after := writes(); after != before {
		t.Fatalf("an estimate wrote %d payout, reservation or event rows", after-before)
	}

	// Once the treasury is read, what it holds of the native asset stands beside what it needs.
	testutil.SeedCustodyRoot(t, owner, uuid.New(), network, testBitcoinSignetP2WPKH)
	testutil.MustExec(t, owner, `
		INSERT INTO treasury_custody (blockchain_id, chain_asset_id, position, source, treasury_balance)
		VALUES (?, ?, 7, 'node', 0.05)`, network, assetID)
	if read := decodeJSONDocument(t, ask(valid)); read["has"] != "0.05" || read["needs"] != "0.1000201" {
		t.Fatalf("with a reading, the estimate = %v; want the treasury's 0.05 BTC beside its needs", read)
	}

	// A node that does not price it now leaves the fee unknown, never zero; the treasury's needs stand.
	estimator.fee, estimator.err = nil, errors.New("estimatesmartfee: insufficient data")
	if unknown := decodeJSONDocument(t, ask(valid)); unknown["fee"] != nil || unknown["needs"] != "0.1000201" {
		t.Fatalf("an unpriced estimate = %v", unknown)
	}
	for field, query := range map[string]url.Values{
		"asset":       {"asset": {uuid.NewString()}, "destination": valid["destination"], "amount": {"1"}},
		"destination": {"asset": {assetID}, "destination": {"not-an-address"}, "amount": {"1"}},
		"amount":      {"asset": {assetID}, "destination": valid["destination"], "amount": {"-1"}},
		"fee_policy":  {"asset": {assetID}, "destination": valid["destination"], "amount": {"1"}, "fee_policy": {"turbo"}},
	} {
		assertFieldError(t, "estimatePayoutFee", ask(query), http.StatusBadRequest, "invalid_request", field)
	}
	unpaid := NewPayoutFeeHandler(api,
		func() map[uuid.UUID]treasurycustody.PayoutCeiling { return nil },
		func() map[uuid.UUID]outbound.FeeEstimator { return nil })
	request := httptest.NewRequest(http.MethodGet, "/api/v1/admin/payouts/fee-estimate?"+valid.Encode(), nil)
	assertCodedError(t, execute(t, unpaid.Estimate, withPublicAPIPrincipal(t, request)),
		http.StatusUnprocessableEntity, "asset_unavailable", "public-api-test")
}
