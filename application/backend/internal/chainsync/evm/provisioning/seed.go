// Package provisioning seeds the per-network canonical configuration the EVM
// runtime reads at startup, over the shared chainsync/provisioning seeder:
// the eip155 CAIP-2 identity, 18 native decimals and the audit strings.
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

// Network is one EVM network to provision; the native coin is resolved from
// the seeded blockchain rows.
type Network struct {
	BlockchainID          uuid.UUID
	ChainID               int64
	NativeDecimals        int
	RequiredConfirmations int64
}

// SeedEVMCanonical provisions the canonical config rows for every network in
// one transaction; rows that already exist are left untouched.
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
			// The operator owns the sweep capability; a reconcile would undo their policy.
			OperatorOwnsSweep: true,
		})
	}
	return shared.Seed(ctx, db, sharedNetworks, owner)
}
