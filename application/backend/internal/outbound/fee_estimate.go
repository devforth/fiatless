package outbound

import (
	"context"
	"encoding/json"
	"math/big"

	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
)

// A payout as the New payout form would send it: its asset's standard and identity, as chain_assets stores them, a
// canonical destination, and the amount in the asset's atomic units.
type FeeQuestion struct {
	NetworkID   uuid.UUID
	Standard    models.AssetStandard
	Identity    json.RawMessage
	Destination string
	Amount      *big.Int
	FeePolicy   models.WithdrawalFeePolicy
}

// What a payout would pay its network now, in the native asset's atomic units: the lane's own pricing as a dry run.
// It signs nothing, holds nothing and writes nothing, so it never changes what a payout's reservation holds.
type FeeEstimator interface {
	EstimatePayoutFee(ctx context.Context, question FeeQuestion) (*big.Int, error)
}

// The contract, mint or issuer an asset's identity names; "" for a native asset.
func IdentityField(identity json.RawMessage, field string) string {
	var fields map[string]any
	if json.Unmarshal(identity, &fields) != nil {
		return ""
	}
	value, _ := fields[field].(string)
	return value
}
