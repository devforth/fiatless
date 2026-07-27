// Package provisioning seeds the immutable per-network canonical configuration
// the EVM runtime reads at startup. The rows and their ordering are shared with
// every other chain and live in chainsync/provisioning; this package supplies
// only what is EVM's own: the eip155 CAIP-2 identity, 18 native decimals, and
// the audit strings recorded on those immutable rows.
package provisioning

import (
	"context"
	"strconv"

	shared "fiatless/internal/chainsync/provisioning"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	defaultNativeDecimals = 18
	provisioningReason    = "canonical EVM provisioning"
	verificationSource    = "provisioning:evm-testnet"
)

// Network is one EVM network to provision. BlockchainID and ChainID must match
// the runtime configuration exactly; the native coin is resolved from the
// already-seeded blockchain→chain rows, so no coin code is duplicated here.
type Network struct {
	BlockchainID          uuid.UUID
	ChainID               int64
	NativeDecimals        int
	RequiredConfirmations int64
}

// DeriveCanonicalAssetID returns the deterministic id of a network's canonical
// asset for a stable asset key ("native", or an ERC-20 contract address).
func DeriveCanonicalAssetID(blockchainID uuid.UUID, assetKey string) uuid.UUID {
	return shared.DeriveCanonicalAssetID(blockchainID, assetKey)
}

// SeedEVMCanonical provisions the canonical config rows for every network in one
// transaction. It is idempotent and returns an error only on a genuine failure;
// rows that already exist are left untouched.
func SeedEVMCanonical(ctx context.Context, db *gorm.DB, networks []Network, owner string) error {
	sharedNetworks := make([]shared.Network, 0, len(networks))
	for _, network := range networks {
		decimals := network.NativeDecimals
		if decimals == 0 {
			decimals = defaultNativeDecimals
		}
		reference := ""
		if network.ChainID > 0 {
			reference = strconv.FormatInt(network.ChainID, 10)
		}
		sharedNetworks = append(sharedNetworks, shared.Network{
			BlockchainID: network.BlockchainID,
			Namespace:    "eip155", Reference: reference,
			NativeDecimals:        decimals,
			RequiredConfirmations: network.RequiredConfirmations,
			ProvisioningReason:    provisioningReason,
			VerificationSource:    verificationSource,
		})
	}
	return shared.Seed(ctx, db, sharedNetworks, owner)
}
