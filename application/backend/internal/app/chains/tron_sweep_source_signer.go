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
	// The reference labels distinguish a deposit-wallet key from the treasury
	// key, so an audit can tell which signed a gas top-up.
	tronSweepSignerKeyReferenceLabel   = "tron-sweep-source"
	tronSweepTreasuryKeyReferenceLabel = "tron-sweep-treasury"
	// tronSweepSignerKeyVersion names the derivation contract, not the key.
	tronSweepSignerKeyVersion = "tron-address-v1"
	// tronSweepCoinType is Tron's SLIP-44 coin type.
	tronSweepCoinType = uint32(195)
)

// registryTronSweepSourceSignerResolver derives the key for one Tron sweep
// source address and returns it wrapped, never raw. Its check is that the
// derived address equals the address the sweep item recorded, which is the
// value the whole lane keys on.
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

// ResolveTronSourceSigner validates the identity, derives the key, then
// compares the derived address against the recorded one: a re-pointed wallet
// index would otherwise sign for the wrong address, and tronoutbound's builder
// takes `from` from the signer.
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
	// NewKeySigner derives the address from the key, so Address() has no error channel.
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
	// The reference records which key without revealing it and must be lowercase
	// throughout, so every component is a UUID or a number. No chain-id component:
	// Tron has none, and a zero would read as "chain zero".
	reference := fmt.Sprintf(
		"local://%s/%s/%s/%s/%s/%s/%d/%d",
		label,
		identity.BlockchainID,
		identity.ProjectID,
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

// validIdentity re-checks every field the resolver is entitled to check. The
// EIP-155 chain id must be zero: a non-zero value means an identity built for
// an EVM chain, whose signing path uses the chain id as a replay fence.
func (resolver *registryTronSweepSourceSignerResolver) validIdentity(
	identity evmsweep.SourceSignerIdentity,
) bool {
	return resolver != nil &&
		!nilEVMSweepResolverDependency(resolver.keyGenerator) &&
		validEVMSweepSignerRole(identity.Role) &&
		// The treasury is the main wallet, which is index 0 by construction.
		(identity.Role != evmsweep.SignerRoleTreasury || identity.WalletIndex == 0) &&
		identity.ProjectID != uuid.Nil &&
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
