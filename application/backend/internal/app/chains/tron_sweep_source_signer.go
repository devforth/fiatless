package chains

import (
	"context"
	"errors"
	"fmt"

	"fiatless/internal/evmsweep"
	"fiatless/internal/tronoutbound"
	keywallet "fiatless/pkg/wallet"

	"github.com/google/uuid"
)

const (
	// Distinct labels so an audit can tell a deposit-wallet key from the treasury key.
	tronSweepSignerKeyReferenceLabel   = "tron-sweep-source"
	tronSweepTreasuryKeyReferenceLabel = "tron-sweep-treasury"
	tronSweepSignerKeyVersion          = "tron-address-v1"
	tronSweepCoinType                  = uint32(195)
)

type registryTronSweepSourceSignerResolver struct {
	blockchainID uuid.UUID
	keyGenerator *keywallet.BIPKeyGenerator
}

func NewTronSweepSourceSignerResolver(
	blockchainID uuid.UUID,
	keyGenerator *keywallet.BIPKeyGenerator,
) (evmsweep.TronSourceSignerResolver, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("Tron sweep source signer requires a blockchain ID")
	}
	if nilEVMSweepResolverDependency(keyGenerator) {
		return nil, errors.New("Tron sweep source signer requires a key generator")
	}
	return &registryTronSweepSourceSignerResolver{
		blockchainID: blockchainID, keyGenerator: keyGenerator,
	}, nil
}

// The derived address must equal the recorded one: a re-pointed index would sign for the wrong address.
func (resolver *registryTronSweepSourceSignerResolver) ResolveTronSourceSigner(
	ctx context.Context,
	identity evmsweep.SourceSignerIdentity,
) (evmsweep.ResolvedTronSourceSigner, error) {
	if ctx == nil {
		return evmsweep.ResolvedTronSourceSigner{}, errors.New("context is required")
	}
	if err := ctx.Err(); err != nil {
		return evmsweep.ResolvedTronSourceSigner{}, err
	}
	if !resolver.validIdentity(identity) {
		return evmsweep.ResolvedTronSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	privateKey, derivationErr := resolver.keyGenerator.CreatePrivateKey(
		tronSweepCoinType, 0, 0, identity.WalletIndex,
	)
	if err := ctx.Err(); err != nil {
		return evmsweep.ResolvedTronSourceSigner{}, err
	}
	if derivationErr != nil || privateKey == nil {
		return evmsweep.ResolvedTronSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	signer, err := tronoutbound.NewKeySigner(privateKey)
	if err != nil {
		return evmsweep.ResolvedTronSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	// Compared exactly: base58check is case-sensitive.
	if signer.Address() != identity.SourceAddress {
		return evmsweep.ResolvedTronSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	label := tronSweepSignerKeyReferenceLabel
	if identity.Role == evmsweep.SignerRoleTreasury {
		label = tronSweepTreasuryKeyReferenceLabel
	}
	// Lowercase throughout, so every component is a UUID or a number; no chain id, Tron has none.
	reference := fmt.Sprintf(
		"local://%s/%s/%s/%s/%s/%d/%d",
		label,
		identity.BlockchainID,
		identity.DepositWalletID,
		identity.WalletMetaID,
		identity.WalletID,
		tronSweepCoinType,
		identity.WalletIndex,
	)
	resolved, err := evmsweep.NewResolvedTronSourceSigner(
		signer, reference, tronSweepSignerKeyVersion,
	)
	if err != nil {
		return evmsweep.ResolvedTronSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	return resolved, nil
}

// A non-zero EIP-155 chain id means an identity built for an EVM chain.
func (resolver *registryTronSweepSourceSignerResolver) validIdentity(
	identity evmsweep.SourceSignerIdentity,
) bool {
	return resolver != nil &&
		!nilEVMSweepResolverDependency(resolver.keyGenerator) &&
		validEVMSweepSignerRole(identity.Role) &&
		// The treasury is the main wallet, which is index 0 by construction.
		(identity.Role != evmsweep.SignerRoleTreasury || identity.WalletIndex == 0) &&
		identity.BlockchainID != uuid.Nil &&
		identity.BlockchainID == resolver.blockchainID &&
		identity.EVMSweepItemID != uuid.Nil &&
		identity.DepositWalletID != uuid.Nil &&
		identity.WalletID != uuid.Nil &&
		identity.WalletMetaID != uuid.Nil &&
		identity.EIP155ChainID == 0 &&
		identity.CoinType == tronSweepCoinType &&
		identity.WalletIndex < firstHardenedBIP32Index &&
		identity.SourceAddress != "" &&
		identity.DerivationPath != ""
}
