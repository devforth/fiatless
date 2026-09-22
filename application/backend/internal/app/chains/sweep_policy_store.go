package chains

import (
	"fmt"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
)

// sweepPolicyRow is one row of chain_sweep_policies, keyed by asset key.
type sweepPolicyRow struct {
	BlockchainID uuid.UUID `gorm:"column:blockchain_id"`
	AssetKey     string    `gorm:"column:asset_key"`
	Minimum      string    `gorm:"column:minimum_sweep_amount"`
	Retain       string    `gorm:"column:retain_amount"`
}

// loadSweepPolicyRows reads the policies for these networks. Amounts are
// re-rendered canonically: numeric::text returns "1.0", which evmsweep refuses.
func loadSweepPolicyRows(db *gorm.DB, blockchainIDs []uuid.UUID) ([]sweepPolicyRow, error) {
	if len(blockchainIDs) == 0 {
		return nil, nil
	}
	var rows []sweepPolicyRow
	if err := db.Raw(`
		SELECT policy.blockchain_id,
		       asset.asset_key,
		       policy.minimum_sweep_amount::text AS minimum_sweep_amount,
		       policy.retain_amount::text AS retain_amount
		  FROM chain_sweep_policies AS policy
		  JOIN chain_assets AS asset
		    ON asset.id = policy.chain_asset_id
		   AND asset.blockchain_id = policy.blockchain_id
		 WHERE policy.blockchain_id IN ?
		 ORDER BY policy.blockchain_id, asset.asset_key
	`, blockchainIDs).Scan(&rows).Error; err != nil {
		return nil, fmt.Errorf("load sweep policies: %w", err)
	}
	for index := range rows {
		for _, amount := range []*string{&rows[index].Minimum, &rows[index].Retain} {
			canonical, err := ledger.ParseExactAmount(*amount)
			if err != nil {
				return nil, fmt.Errorf(
					"sweep policy for %s on %s holds %q, which is not an exact amount: %w",
					rows[index].AssetKey, rows[index].BlockchainID, *amount, err)
			}
			*amount = canonical.String()
		}
	}
	return rows, nil
}

// sweepNetworkBinding binds rows by chain_id on EIP-155, by reference elsewhere.
type sweepNetworkBinding struct {
	ChainID   int64
	Reference string
}

// bindSweepPolicies builds policies with the chain's default freshness bounds.
// Rows for networks not in bindings belong to another replica and are skipped.
func (chain sweepPolicyChain) bindSweepPolicies(
	rows []sweepPolicyRow, bindings map[uuid.UUID]sweepNetworkBinding,
) []evmsweep.AssetPolicy {
	policies := make([]evmsweep.AssetPolicy, 0, len(rows))
	for _, row := range rows {
		binding, ok := bindings[row.BlockchainID]
		if !ok {
			continue
		}
		policies = append(policies, evmsweep.AssetPolicy{
			Namespace:            chain.namespace,
			ChainID:              binding.ChainID,
			Reference:            binding.Reference,
			AssetKey:             row.AssetKey,
			MinimumSweepAmount:   row.Minimum,
			RetainAmount:         row.Retain,
			ObservationMaxAge:    evmsweep.DefaultObservationMaxAge,
			ReferenceMaxBlockGap: chain.referenceMaxBlockGap,
			ProviderQuoteMaxAge:  evmsweep.DefaultProviderQuoteMaxAge,
		})
	}
	return policies
}

// loadBoundSweepPolicies loads and binds one network's policies.
func (chain sweepPolicyChain) loadBoundSweepPolicies(
	db *gorm.DB, networkID uuid.UUID, binding sweepNetworkBinding,
) ([]evmsweep.AssetPolicy, error) {
	rows, err := loadSweepPolicyRows(db, []uuid.UUID{networkID})
	if err != nil {
		return nil, err
	}
	return chain.bindSweepPolicies(
		rows, map[uuid.UUID]sweepNetworkBinding{networkID: binding}), nil
}
