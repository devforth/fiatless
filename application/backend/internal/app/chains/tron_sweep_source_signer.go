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
	// tronSweepSignerKeyReferenceLabel and tronSweepTreasuryKeyReferenceLabel
	// distinguish a deposit-wallet key from the treasury key in the recorded
	// reference. A single label would make an audit unable to tell which key
	// signed a gas top-up.
	tronSweepSignerKeyReferenceLabel   = "tron-sweep-source"
	tronSweepTreasuryKeyReferenceLabel = "tron-sweep-treasury"
	// tronSweepSignerKeyVersion names the derivation contract, not the key. It
	// changes only if the way an address is derived from a key changes.
	tronSweepSignerKeyVersion = "tron-address-v1"
	// tronSweepCoinType is Tron's SLIP-44 coin type.
	tronSweepCoinType = uint32(195)
)

// registryTronSweepSourceSignerResolver derives the key for one Tron sweep
// source address and returns it wrapped, never raw.
//
// It deliberately does NOT reuse the EVM resolver's wallet-manager cross-check.
// That resolver asks registry.EVMWalletManager for the address and compares it
// against the derived one — a genuine second opinion, but the manager is
// EVM-typed and returns an *address.EthereumAddress. The equivalent here is the
// comparison this resolver does make: the derived address must equal the address
// the sweep item recorded, which is the value the whole lane keys on.
type registryTronSweepSourceSignerResolver struct {
	blockchainID uuid.UUID
	keyGenerator keywallet.KeyGenerator
}

func NewTronSweepSourceSignerResolver(
	blockchainID uuid.UUID,
	keyGenerator keywallet.KeyGenerator,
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

// ResolveTronSourceSigner derives the key and proves it owns the recorded address
// before returning it.
//
// The order matters. The identity is validated first, then the key derived, then
// the DERIVED address compared against the one the item recorded. Deriving first
// and trusting the result would mean a wallet index that had been re-pointed
// produced a valid signer for the wrong address — and because
// tronoutbound's builder takes its `from` from the signer rather than from the
// request, nothing downstream would notice.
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
	// NewKeySigner derives the address from the key and fails if it cannot, which
	// is why Address() below has no error channel to check.
	signer, err := tronoutbound.NewKeySigner(privateKey)
	if err != nil {
		return evmsweep.ResolvedTronSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	// The derived address must be the one the item recorded, compared EXACTLY.
	// Base58check is case-sensitive, so a folded comparison here would accept an
	// address that is not this key's.
	if signer.Address() != identity.SourceAddress {
		return evmsweep.ResolvedTronSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	label := tronSweepSignerKeyReferenceLabel
	if identity.Role == evmsweep.SignerRoleTreasury {
		label = tronSweepTreasuryKeyReferenceLabel
	}
	// The reference records WHICH key without revealing it, and must be lowercase
	// throughout — validSignerKeyReference enforces that. Every component here is
	// a UUID or a number, so no address (and therefore no base58 case) enters it.
	//
	// There is no chain-id component, unlike the EVM reference: Tron has none, and
	// writing a zero would read as "chain zero" rather than "not applicable".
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

// validIdentity re-checks every field the resolver is entitled to check.
//
// The EIP-155 chain id must be ZERO. A non-zero value would mean the identity was
// built for an account-model chain, and returning a Tron key for it would sign
// bytes no EVM node accepts — or worse, would pass a Tron key to an EVM signing
// path where the chain id is a real replay fence.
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
