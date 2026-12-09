package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"math/big"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// One immutable revision of a network's fee policy (evm_fee_policies); the newest governs from the next start.
type PolicyRevision struct {
	Revision int64
	Policy   NetworkPolicy
}

type policyRow struct {
	BlockchainID           uuid.UUID `gorm:"column:blockchain_id"`
	Revision               int64     `gorm:"column:revision"`
	GasHeadroomBPS         uint64    `gorm:"column:gas_headroom_bps"`
	BaseFeeHeadroomBPS     uint64    `gorm:"column:base_fee_headroom_bps"`
	SlowFeeMultiplierBPS   uint64    `gorm:"column:slow_fee_multiplier_bps"`
	NormalFeeMultiplierBPS uint64    `gorm:"column:normal_fee_multiplier_bps"`
	FastFeeMultiplierBPS   uint64    `gorm:"column:fast_fee_multiplier_bps"`
	MaximumGasLimit        uint64    `gorm:"column:maximum_gas_limit"`
	MaximumFeePerGas       string    `gorm:"column:maximum_fee_per_gas_atomic"`
	MaximumTotalFee        string    `gorm:"column:maximum_total_fee_atomic"`
}

func (row policyRow) policy() (NetworkPolicy, error) {
	perGas, perGasOK := new(big.Int).SetString(row.MaximumFeePerGas, 10)
	total, totalOK := new(big.Int).SetString(row.MaximumTotalFee, 10)
	if !perGasOK || !totalOK {
		return NetworkPolicy{}, errors.New("a fee ceiling is not a whole number")
	}
	policy := NetworkPolicy{
		GasHeadroomBPS: row.GasHeadroomBPS, BaseFeeHeadroomBPS: row.BaseFeeHeadroomBPS,
		SlowFeeMultiplierBPS: row.SlowFeeMultiplierBPS, NormalFeeMultiplierBPS: row.NormalFeeMultiplierBPS,
		FastFeeMultiplierBPS: row.FastFeeMultiplierBPS, MaximumGasLimit: row.MaximumGasLimit,
		MaximumFeePerGasAtomic: perGas, MaximumTotalFeeAtomic: total,
	}
	return policy, policy.Validate()
}

// Each network's newest revision. One that does not validate is refused, never answered with an older revision or a
// default; a network with none is in neither map.
func NewestPolicies(
	ctx context.Context, db *gorm.DB, networkIDs []uuid.UUID,
) (map[uuid.UUID]PolicyRevision, map[uuid.UUID]error, error) {
	newest, refused := map[uuid.UUID]PolicyRevision{}, map[uuid.UUID]error{}
	if len(networkIDs) == 0 {
		return newest, refused, nil
	}
	var rows []policyRow
	if err := db.WithContext(ctx).Raw(`
		SELECT DISTINCT ON (blockchain_id) blockchain_id, revision, gas_headroom_bps, base_fee_headroom_bps,
		       slow_fee_multiplier_bps, normal_fee_multiplier_bps, fast_fee_multiplier_bps, maximum_gas_limit,
		       maximum_fee_per_gas_atomic::text AS maximum_fee_per_gas_atomic,
		       maximum_total_fee_atomic::text AS maximum_total_fee_atomic
		  FROM evm_fee_policies
		 WHERE blockchain_id IN ?
		 ORDER BY blockchain_id, revision DESC`, networkIDs).Scan(&rows).Error; err != nil {
		return nil, nil, fmt.Errorf("read the EVM fee policies: %w", err)
	}
	for _, row := range rows {
		policy, err := row.policy()
		if err != nil {
			refused[row.BlockchainID] = fmt.Errorf("fee policy revision %d is invalid: %w", row.Revision, err)
			continue
		}
		newest[row.BlockchainID] = PolicyRevision{Revision: row.Revision, Policy: policy}
	}
	return newest, refused, nil
}

// Refused when another writer took the revision first.
var ErrPolicyRevisionTaken = errors.New("that EVM fee policy revision was written meanwhile")

// A revision as the operator audit records it.
func PolicyAudit(revision int64, policy NetworkPolicy) map[string]any {
	return map[string]any{
		"revision": revision, "gas_headroom_bps": policy.GasHeadroomBPS,
		"base_fee_headroom_bps": policy.BaseFeeHeadroomBPS, "slow_fee_multiplier_bps": policy.SlowFeeMultiplierBPS,
		"normal_fee_multiplier_bps": policy.NormalFeeMultiplierBPS, "fast_fee_multiplier_bps": policy.FastFeeMultiplierBPS,
		"maximum_gas_limit": policy.MaximumGasLimit, "maximum_fee_per_gas_atomic": policy.MaximumFeePerGasAtomic.String(),
		"maximum_total_fee_atomic": policy.MaximumTotalFeeAtomic.String(),
	}
}

// Writes the revision after current (0 when the network has none); the database stamps the time.
func WritePolicyRevision(
	tx *gorm.DB, networkID uuid.UUID, current int64, policy NetworkPolicy, createdBy, reason string,
) (int64, error) {
	if err := policy.Validate(); err != nil {
		return 0, err
	}
	revision := current + 1
	result := tx.Exec(`
		INSERT INTO evm_fee_policies (
			blockchain_id, revision, gas_headroom_bps, base_fee_headroom_bps, slow_fee_multiplier_bps,
			normal_fee_multiplier_bps, fast_fee_multiplier_bps, maximum_gas_limit, maximum_fee_per_gas_atomic,
			maximum_total_fee_atomic, created_by, change_reason)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?::numeric, ?::numeric, ?, ?)
		ON CONFLICT (blockchain_id, revision) DO NOTHING`,
		networkID, revision, policy.GasHeadroomBPS, policy.BaseFeeHeadroomBPS, policy.SlowFeeMultiplierBPS,
		policy.NormalFeeMultiplierBPS, policy.FastFeeMultiplierBPS, policy.MaximumGasLimit,
		policy.MaximumFeePerGasAtomic.String(), policy.MaximumTotalFeeAtomic.String(), createdBy, reason)
	if result.Error != nil {
		return 0, fmt.Errorf("write EVM fee policy revision %d: %w", revision, result.Error)
	}
	if result.RowsAffected == 0 {
		return 0, ErrPolicyRevisionTaken
	}
	return revision, nil
}
