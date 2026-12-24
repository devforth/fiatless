package provisioning

import (
	"context"
	"strconv"

	shared "github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	// Every EVM lane reads the native coin in wei.
	nativeDecimals     = 18
	provisioningReason = "canonical EVM provisioning"
	verificationSource = "provisioning:evm"
)

type Network struct {
	BlockchainID          uuid.UUID
	ChainID               int64
	RequiredConfirmations int64
}

// Rows that already exist are left untouched.
func SeedEVMCanonical(ctx context.Context, db *gorm.DB, networks []Network, owner string) error {
	sharedNetworks := make([]shared.Network, 0, len(networks))
	for _, network := range networks {
		reference := ""
		if network.ChainID > 0 {
			reference = strconv.FormatInt(network.ChainID, 10)
		}
		sharedNetworks = append(sharedNetworks, shared.Network{
			BlockchainID: network.BlockchainID,
			Namespace:    "eip155", Reference: reference,
			NativeDecimals:        nativeDecimals,
			RequiredConfirmations: network.RequiredConfirmations,
			ProvisioningReason:    provisioningReason,
			VerificationSource:    verificationSource,
		})
	}
	return shared.Seed(ctx, db, sharedNetworks, owner)
}
