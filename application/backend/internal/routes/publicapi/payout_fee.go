package publicapi

import (
	"encoding/json"
	"errors"
	"math/big"
	"net/http"

	"github.com/devforth/fiatless/application/backend/internal/applog"
	"github.com/devforth/fiatless/application/backend/internal/ledger"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/routes"
	"github.com/devforth/fiatless/application/backend/internal/treasurycustody"
	"github.com/devforth/fiatless/application/backend/internal/withdrawaldestination"

	"github.com/google/uuid"
	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// The New payout form's fee line, before anything is created: the fee its payout lane's own dry run prices now, and
// whether the treasury can hold the payout and the most that lane holds for its fee.
type PayoutFeeHandler struct {
	db         *gorm.DB
	ceilings   func() map[uuid.UUID]treasurycustody.PayoutCeiling
	estimators func() map[uuid.UUID]outbound.FeeEstimator
}

func NewPayoutFeeHandler(
	db *gorm.DB, ceilings func() map[uuid.UUID]treasurycustody.PayoutCeiling,
	estimators func() map[uuid.UUID]outbound.FeeEstimator,
) *PayoutFeeHandler {
	return &PayoutFeeHandler{db: db, ceilings: ceilings, estimators: estimators}
}

func (h *PayoutFeeHandler) Register(router *routes.Router) {
	router.Handle("GET /api/v1/admin/payouts/fee-estimate", adaptError(h.Estimate))
}

// Amounts in the network's native asset. payable is the asset's, as the treasury overview reads it.
type payoutFeeEstimateResponse struct {
	NetworkID    uuid.UUID `json:"network_id"`
	NativeSymbol string    `json:"native_symbol"`
	Fee          *string   `json:"fee"`
	Reserve      string    `json:"reserve"`
	Payable      string    `json:"payable"`
	Needs        string    `json:"needs"`
	Has          *string   `json:"has"`
}

type payoutFeeAsset struct {
	NetworkID      uuid.UUID
	Standard       models.AssetStandard
	Identity       json.RawMessage
	Decimals       *int
	ChainCode      string
	Network        models.BlockchainNetwork
	NativeAssetID  uuid.UUID
	NativeDecimals int32
	NativeSymbol   string
}

func (h *PayoutFeeHandler) Estimate(w http.ResponseWriter, r *http.Request) error {
	w.Header().Set("Cache-Control", "no-store")
	if _, err := principalFromRequest(r); err != nil {
		return err
	}
	values, err := queryValues(r)
	if err != nil {
		return err
	}
	if err := validateQuery(values, "asset", "destination", "amount", "fee_policy"); err != nil {
		return err
	}
	raw, _ := singleQueryValue(values, "asset")
	assetID, err := parseNonzeroUUID(raw)
	if err != nil {
		return invalidField("asset", err)
	}
	destination, _ := singleQueryValue(values, "destination")
	if err := validatePlainValue(destination, 512); err != nil {
		return invalidField("destination", err)
	}
	raw, _ = singleQueryValue(values, "amount")
	amount, err := ledger.ParseExactAmount(raw)
	if !httpAmountPattern.MatchString(raw) || err != nil || amount.Cmp(ledger.ExactAmount{}) <= 0 {
		return invalidField("amount", err)
	}
	feePolicy := models.WithdrawalFeePolicyNormal
	if raw, ok := singleQueryValue(values, "fee_policy"); ok {
		if feePolicy = models.WithdrawalFeePolicy(raw); !feePolicy.Valid() {
			return invalidField("fee_policy", nil)
		}
	}
	if h.db == nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", nil)
	}
	var asset payoutFeeAsset
	if result := h.db.WithContext(r.Context()).Raw(`
		SELECT asset.blockchain_id AS network_id, asset.standard, asset.identity, asset.decimals,
		       chain.code AS chain_code, blockchain.network, native.id AS native_asset_id,
		       native.decimals AS native_decimals, blockchain.symbol AS native_symbol
		  FROM chain_assets AS asset
		  JOIN blockchains AS blockchain ON blockchain.id = asset.blockchain_id
		  JOIN chains AS chain ON chain.id = blockchain.chain_id
		  JOIN chain_assets AS native ON native.blockchain_id = asset.blockchain_id AND native.standard = ?
		 WHERE asset.id = ?`, models.AssetStandardNative, assetID).Scan(&asset); result.Error != nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", result.Error)
	} else if result.RowsAffected == 0 {
		return fieldError("asset", "asset names no asset on this install", errors.New("unknown asset"))
	}
	ceiling, paid := h.ceilings()[asset.NetworkID]
	estimator := h.estimators()[asset.NetworkID]
	if !paid || estimator == nil {
		return apiError(http.StatusUnprocessableEntity, errorCodeAssetUnavailable, "no payout lane runs this network",
			nil)
	}
	canonical, err := withdrawaldestination.Validate(withdrawaldestination.Config{
		ChainCode: asset.ChainCode, Network: asset.Network, AssetStandard: asset.Standard,
		DestinationType: withdrawaldestination.DestinationTypeFor(asset.Standard), Address: destination,
	})
	if err != nil {
		return invalidField("destination", err)
	}
	// An issued XRPL currency has no atomic unit; its lane's fee is fixed whatever the amount.
	atomic := new(big.Int)
	if asset.Decimals != nil {
		if atomic, err = amount.AtomicUnits(uint32(*asset.Decimals)); err != nil { //nolint:gosec // G115: chain_assets holds 0..255
			return invalidField("amount", err)
		}
	}
	native := asset.Standard == models.AssetStandardNative
	response := payoutFeeEstimateResponse{
		NetworkID: asset.NetworkID, NativeSymbol: asset.NativeSymbol, Payable: "0",
		Reserve: units(feeReserve(ceiling, native), asset.NativeDecimals),
	}
	// Unknown, never zero: a node that does not answer leaves the line blank, and the payout itself is still taken.
	if fee, err := estimator.EstimatePayoutFee(r.Context(), outbound.FeeQuestion{
		NetworkID: asset.NetworkID, Standard: asset.Standard, Identity: asset.Identity,
		Destination: canonical.CanonicalAddress, Amount: atomic, FeePolicy: feePolicy,
	}); err != nil {
		applog.L().Info("a payout fee estimate is unknown: the node did not price it", "network_id", asset.NetworkID,
			"asset_id", assetID, "error", err)
	} else {
		text := units(fee, asset.NativeDecimals)
		response.Fee = &text
	}
	needs := decimal.NewFromBigInt(feeReserve(ceiling, native), -asset.NativeDecimals)
	if native {
		needs = needs.Add(decimal.NewFromBigInt(atomic, -asset.NativeDecimals))
	}
	response.Needs = needs.String()
	networks, err := treasurycustody.Overview(r.Context(), h.db, h.ceilings())
	if err != nil {
		return apiError(http.StatusInternalServerError, errorCodeInternal, "internal error", err)
	}
	for _, network := range networks {
		for _, row := range network.Assets {
			if row.AssetID == assetID {
				response.Payable = row.Payable
			}
			// What the treasury holds of the native asset at its reading, less what payouts in flight hold of it.
			if row.AssetID == asset.NativeAssetID && row.Custody != nil {
				treasury, readErr := decimal.NewFromString(row.Custody.Treasury)
				held, heldErr := decimal.NewFromString(row.Ledger.Held)
				if readErr == nil && heldErr == nil {
					text := decimal.Max(treasury.Sub(held), decimal.Zero).String()
					response.Has = &text
				}
			}
		}
	}
	return writeJSON(w, http.StatusOK, response)
}

// The most one payout holds of the native asset for its fee, with the balance the treasury must keep: a token payout
// its TokenFee, a native one its Fee; Bitcoin's gate prices one coin and the change at the ceiling rate.
func feeReserve(ceiling treasurycustody.PayoutCeiling, native bool) *big.Int {
	reserve := new(big.Int)
	switch {
	case ceiling.SatPerVByte > 0:
		reserve.SetInt64(ceiling.SatPerVByte*(ceiling.FixedVBytes+ceiling.InputVBytes+ceiling.ChangeVBytes) +
			ceiling.ChangeDust)
	case native && ceiling.Fee != nil:
		reserve.Set(ceiling.Fee)
	case !native && ceiling.TokenFee != nil:
		reserve.Set(ceiling.TokenFee)
	}
	if ceiling.Floor != nil {
		reserve.Add(reserve, ceiling.Floor)
	}
	return reserve
}

func units(atomic *big.Int, decimals int32) string {
	return decimal.NewFromBigInt(atomic, -decimals).String()
}
