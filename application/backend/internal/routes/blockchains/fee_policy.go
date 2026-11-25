package blockchains

import (
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"strings"

	"fiatless/internal/apiauth"
	"fiatless/internal/apperr"
	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/evmoutbound"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/routes"
	"fiatless/pkg/utils"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The three ceilings are required; an estimation field left out keeps the newest revision's, or takes the default.
type SetFeePolicyRequest struct {
	MaximumGasLimit        uint64  `json:"maximum_gas_limit"`
	MaximumFeePerGasAtomic string  `json:"maximum_fee_per_gas_atomic"`
	MaximumTotalFeeAtomic  string  `json:"maximum_total_fee_atomic"`
	GasHeadroomBPS         *uint64 `json:"gas_headroom_bps"`
	BaseFeeHeadroomBPS     *uint64 `json:"base_fee_headroom_bps"`
	SlowFeeMultiplierBPS   *uint64 `json:"slow_fee_multiplier_bps"`
	NormalFeeMultiplierBPS *uint64 `json:"normal_fee_multiplier_bps"`
	FastFeeMultiplierBPS   *uint64 `json:"fast_fee_multiplier_bps"`
	ChangeReason           string  `json:"change_reason"`
}

type FeePolicyChange struct {
	BlockchainID           uuid.UUID `json:"blockchain_id"`
	Revision               int64     `json:"revision"`
	PreviousRevision       int64     `json:"previous_revision"`
	GasHeadroomBPS         uint64    `json:"gas_headroom_bps"`
	BaseFeeHeadroomBPS     uint64    `json:"base_fee_headroom_bps"`
	SlowFeeMultiplierBPS   uint64    `json:"slow_fee_multiplier_bps"`
	NormalFeeMultiplierBPS uint64    `json:"normal_fee_multiplier_bps"`
	FastFeeMultiplierBPS   uint64    `json:"fast_fee_multiplier_bps"`
	MaximumGasLimit        uint64    `json:"maximum_gas_limit"`
	MaximumFeePerGasAtomic string    `json:"maximum_fee_per_gas_atomic"`
	MaximumTotalFeeAtomic  string    `json:"maximum_total_fee_atomic"`
	// The api prices with a revision from its next start.
	Status string `json:"status"`
}

// In both modes: the limits are a network's own, and mainnet has no other place to change them.
type FeePolicyHandler struct{ db *gorm.DB }

func NewFeePolicyHandler(db *gorm.DB) *FeePolicyHandler { return &FeePolicyHandler{db: db} }

func (h *FeePolicyHandler) Register(router *routes.Router) {
	router.Handle("POST /api/v1/blockchains/{id}/fee-policy", apperr.Wrap(h.SetFeePolicy))
}

func (h *FeePolicyHandler) SetFeePolicy(w http.ResponseWriter, r *http.Request) error {
	blockchainID, err := uuid.Parse(r.PathValue("id"))
	if err != nil {
		return apperr.E(apperr.Invalid, "blockchain id must be a uuid", err)
	}
	principal, ok := apiauth.PrincipalFromContext(r.Context())
	if !ok {
		return apperr.E(apperr.Unauthorized, "unauthorized", nil)
	}
	operator := "operator:" + principal.KeyID()
	var request SetFeePolicyRequest
	if err := routes.DecodeJSON(r, &request); err != nil {
		return err
	}
	reason := strings.TrimSpace(request.ChangeReason)
	if reason == "" {
		return apperr.E(apperr.Invalid, "change_reason is required", nil)
	}
	if h == nil || h.db == nil {
		return apperr.E(apperr.Internal, "the fee policy store is unavailable", nil)
	}

	var response FeePolicyChange
	err = h.db.WithContext(r.Context()).Transaction(func(tx *gorm.DB) error {
		var evm bool
		if err := tx.Raw(`
			SELECT EXISTS (SELECT 1 FROM blockchains WHERE id = @id AND network = 'EVM')
			    OR EXISTS (SELECT 1 FROM chain_runtime_identities WHERE blockchain_id = @id AND namespace = @namespace)`,
			map[string]any{"id": blockchainID, "namespace": runtimeconfig.EVMRuntimeIdentityNamespace}).
			Scan(&evm).Error; err != nil {
			return apperr.E(apperr.Internal, "could not read the network", err)
		}
		if !evm {
			return apperr.E(apperr.NotFound, "no EVM network has this id", nil)
		}
		var latest int64
		if err := tx.Raw(`SELECT COALESCE(max(revision), 0) FROM evm_fee_policies WHERE blockchain_id = ?`,
			blockchainID).Scan(&latest).Error; err != nil {
			return apperr.E(apperr.Internal, "could not read the fee policy", err)
		}
		newest, _, err := evmoutbound.NewestPolicies(r.Context(), tx, []uuid.UUID{blockchainID})
		if err != nil {
			return apperr.E(apperr.Internal, "could not read the fee policy", err)
		}
		current, valid := newest[blockchainID]
		policy, err := request.policy(current.Policy, valid)
		if err != nil {
			return apperr.E(apperr.Invalid, "invalid fee policy: "+err.Error(), err)
		}
		if valid && samePolicy(current.Policy, policy) {
			return apperr.E(apperr.Conflict, fmt.Sprintf("revision %d already sets these limits", latest), nil)
		}
		revision, err := evmoutbound.WritePolicyRevision(tx, blockchainID, latest, policy, operator, reason)
		if errors.Is(err, evmoutbound.ErrPolicyRevisionTaken) {
			return apperr.E(apperr.Conflict, "the fee policy changed meanwhile; read it and try again", err)
		}
		if err != nil {
			return apperr.E(apperr.Internal, "could not record the fee policy", err)
		}
		response = feePolicyChange(blockchainID, revision, latest, policy)
		var before map[string]any
		if valid {
			before = feePolicyAudit(current.Revision, current.Policy)
		}
		after := feePolicyAudit(revision, policy)
		after["change_reason"] = reason
		if err := repositories.RecordOperatorAudit(tx, operator, "fee_policy.configure", "blockchain",
			blockchainID.String(), before, after); err != nil {
			return apperr.E(apperr.Internal, "could not record the fee policy change", err)
		}
		return nil
	})
	if err != nil {
		return err
	}
	return utils.RespondWithJSON(w, http.StatusOK, response)
}

// The ceilings as given; each estimation field as given, else the current revision's, else the default.
func (request SetFeePolicyRequest) policy(current evmoutbound.NetworkPolicy, valid bool) (evmoutbound.NetworkPolicy, error) {
	policy, err := ceilingsPolicy(request.MaximumGasLimit, request.MaximumFeePerGasAtomic, request.MaximumTotalFeeAtomic)
	if err != nil {
		return policy, err
	}
	if valid {
		current.MaximumGasLimit = policy.MaximumGasLimit
		current.MaximumFeePerGasAtomic, current.MaximumTotalFeeAtomic = policy.MaximumFeePerGasAtomic, policy.MaximumTotalFeeAtomic
		policy = current
	}
	for _, field := range []struct {
		given *uint64
		into  *uint64
	}{
		{request.GasHeadroomBPS, &policy.GasHeadroomBPS}, {request.BaseFeeHeadroomBPS, &policy.BaseFeeHeadroomBPS},
		{request.SlowFeeMultiplierBPS, &policy.SlowFeeMultiplierBPS},
		{request.NormalFeeMultiplierBPS, &policy.NormalFeeMultiplierBPS},
		{request.FastFeeMultiplierBPS, &policy.FastFeeMultiplierBPS},
	} {
		if field.given != nil {
			*field.into = *field.given
		}
	}
	if err := policy.Validate(); err != nil {
		return policy, errors.New("each fee multiplier is 10000 to 100000 basis points, slow <= normal <= fast")
	}
	return policy, nil
}

// The three ceilings, in the chain's gas and its native wei, with the default estimation.
func ceilingsPolicy(gasLimit uint64, perGas, total string) (evmoutbound.NetworkPolicy, error) {
	if gasLimit == 0 || gasLimit > math.MaxInt64 {
		return evmoutbound.NetworkPolicy{}, errors.New("maximum_gas_limit must be a whole number of gas above 0")
	}
	maximumFeePerGas, ok := new(big.Int).SetString(perGas, 10)
	if !ok || maximumFeePerGas.String() != perGas || maximumFeePerGas.Sign() <= 0 || maximumFeePerGas.BitLen() > 256 {
		return evmoutbound.NetworkPolicy{}, errors.New("maximum_fee_per_gas_atomic must be a whole number of wei above 0")
	}
	maximumTotalFee, ok := new(big.Int).SetString(total, 10)
	if !ok || maximumTotalFee.String() != total || maximumTotalFee.Sign() <= 0 || maximumTotalFee.BitLen() > 256 {
		return evmoutbound.NetworkPolicy{}, errors.New("maximum_total_fee_atomic must be a whole number of wei above 0")
	}
	return evmoutbound.WithEstimationDefaults(gasLimit, maximumFeePerGas, maximumTotalFee), nil
}

func samePolicy(left, right evmoutbound.NetworkPolicy) bool {
	a, leftErr := evmoutbound.NetworkPolicyDigest(left, models.WithdrawalFeePolicyNormal)
	b, rightErr := evmoutbound.NetworkPolicyDigest(right, models.WithdrawalFeePolicyNormal)
	return leftErr == nil && rightErr == nil && a == b
}

func feePolicyChange(blockchainID uuid.UUID, revision, previous int64, policy evmoutbound.NetworkPolicy) FeePolicyChange {
	return FeePolicyChange{
		BlockchainID: blockchainID, Revision: revision, PreviousRevision: previous,
		GasHeadroomBPS: policy.GasHeadroomBPS, BaseFeeHeadroomBPS: policy.BaseFeeHeadroomBPS,
		SlowFeeMultiplierBPS: policy.SlowFeeMultiplierBPS, NormalFeeMultiplierBPS: policy.NormalFeeMultiplierBPS,
		FastFeeMultiplierBPS: policy.FastFeeMultiplierBPS, MaximumGasLimit: policy.MaximumGasLimit,
		MaximumFeePerGasAtomic: policy.MaximumFeePerGasAtomic.String(),
		MaximumTotalFeeAtomic:  policy.MaximumTotalFeeAtomic.String(),
		Status:                 "pending_restart",
	}
}

func feePolicyAudit(revision int64, policy evmoutbound.NetworkPolicy) map[string]any {
	return map[string]any{
		"revision": revision, "gas_headroom_bps": policy.GasHeadroomBPS,
		"base_fee_headroom_bps": policy.BaseFeeHeadroomBPS, "slow_fee_multiplier_bps": policy.SlowFeeMultiplierBPS,
		"normal_fee_multiplier_bps": policy.NormalFeeMultiplierBPS, "fast_fee_multiplier_bps": policy.FastFeeMultiplierBPS,
		"maximum_gas_limit": policy.MaximumGasLimit, "maximum_fee_per_gas_atomic": policy.MaximumFeePerGasAtomic.String(),
		"maximum_total_fee_atomic": policy.MaximumTotalFeeAtomic.String(),
	}
}
