package evmsweep

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"fiatless/internal/evmoutbound"
	"fiatless/internal/outbound"
	"fiatless/internal/solanaoutbound"
	"fiatless/internal/tronoutbound"
	"fiatless/internal/xrploutbound"

	"github.com/google/uuid"
)

// The sweep identities over the outbound lanes' deposit keys, each with the checks and key evidence it had in app/chains.
const (
	evmSweepSignerKeyReferenceLabel = "evm-deposit-wallet-v1"
	// Separate label: reusing the deposit one would record a treasury spend against a customer's wallet.
	evmSweepTreasuryKeyReferenceLabel = "evm-treasury-wallet-v1"
	evmSweepSignerKeyVersion          = "evm-address-v1"

	tronSweepSignerKeyReferenceLabel   = "tron-sweep-source"
	tronSweepTreasuryKeyReferenceLabel = "tron-sweep-treasury"
	tronSweepSignerKeyVersion          = "tron-address-v1"

	// Both keys sign every consolidation (treasury pays the fee, deposit wallet is the authority), so the labels differ.
	solanaSweepSignerKeyReferenceLabel   = "solana-sweep-source"
	solanaSweepTreasuryKeyReferenceLabel = "solana-sweep-treasury"
	solanaSweepSignerKeyVersion          = "solana-address-v1"

	// The only role: an XRPL Payment is signed by the account the money leaves, so no treasury label.
	xrplSweepSignerKeyReferenceLabel = "xrpl-sweep-source"
	xrplSweepSignerKeyVersion        = "xrpl-address-v1"
)

type evmDepositKeyResolver struct {
	keys    *evmoutbound.DepositKeys
	chainID int64
}

func NewSourceSignerResolver(keys *evmoutbound.DepositKeys, chainID int64) (SourceSignerResolver, error) {
	if keys == nil {
		return nil, errors.New("EVM sweep source signer requires deposit keys")
	}
	if chainID <= 0 {
		return nil, errors.New("EVM sweep source signer requires a positive EIP-155 chain ID")
	}
	return evmDepositKeyResolver{keys: keys, chainID: chainID}, nil
}

func (resolver evmDepositKeyResolver) ResolveSourceSigner(
	ctx context.Context, identity SourceSignerIdentity,
) (ResolvedSourceSigner, error) {
	if ctx == nil || !resolver.validIdentity(identity) {
		return ResolvedSourceSigner{}, ErrInvalidSourceSignerIdentity
	}
	signer, err := resolver.keys.Signer(ctx, outbound.DepositKey{
		WalletID: identity.WalletID, DerivationPath: identity.DerivationPath, Address: identity.SourceAddress,
	})
	if err != nil {
		return ResolvedSourceSigner{}, sourceSignerRefusal(err)
	}
	label := evmSweepSignerKeyReferenceLabel
	if identity.Role == SignerRoleTreasury {
		label = evmSweepTreasuryKeyReferenceLabel
	}
	reference := fmt.Sprintf("local://%s/%s/%d/%s/%s/%s/%d/%d", label, identity.BlockchainID,
		identity.EIP155ChainID, identity.DepositWalletID, identity.WalletMetaID, identity.WalletID,
		identity.CoinType, identity.WalletIndex)
	resolved, err := NewResolvedSourceSigner(signer, reference, evmSweepSignerKeyVersion)
	if err != nil {
		return ResolvedSourceSigner{}, ErrSourceSignerMismatch
	}
	return resolved, nil
}

func (resolver evmDepositKeyResolver) validIdentity(identity SourceSignerIdentity) bool {
	return identity.Role.valid() &&
		// The treasury is the main wallet, which is index 0 by construction.
		(identity.Role != SignerRoleTreasury || identity.WalletIndex == 0) &&
		identity.BlockchainID != uuid.Nil && identity.BlockchainID == resolver.keys.BlockchainID() &&
		identity.EVMSweepItemID != uuid.Nil && identity.DepositWalletID != uuid.Nil &&
		identity.WalletID != uuid.Nil && identity.WalletMetaID != uuid.Nil &&
		identity.EIP155ChainID == resolver.chainID && identity.CoinType == resolver.keys.CoinType() &&
		identity.WalletIndex < firstHardenedSweepBIP32Index &&
		canonicalLowerSweepAddress(identity.SourceAddress) &&
		identity.DerivationPath == bip44SweepPath(identity.CoinType, identity.WalletIndex)
}

type tronDepositKeyResolver struct {
	keys         *tronoutbound.DepositKeys
	blockchainID uuid.UUID
}

func NewTronSourceSignerResolver(
	blockchainID uuid.UUID, keys *tronoutbound.DepositKeys,
) (TronSourceSignerResolver, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("Tron sweep source signer requires a blockchain ID")
	}
	if keys == nil {
		return nil, errors.New("Tron sweep source signer requires deposit keys")
	}
	return tronDepositKeyResolver{keys: keys, blockchainID: blockchainID}, nil
}

// The key is derived at the identity's index and must hold its recorded address.
func (resolver tronDepositKeyResolver) ResolveTronSourceSigner(
	ctx context.Context, identity SourceSignerIdentity,
) (ResolvedTronSourceSigner, error) {
	if err := contextRequired(ctx); err != nil {
		return ResolvedTronSourceSigner{}, err
	}
	if !validAccountIdentity(identity, resolver.blockchainID, TronProfile.CoinType,
		SignerRoleDepositWallet, SignerRoleTreasury) {
		return ResolvedTronSourceSigner{}, ErrSourceSignerMismatch
	}
	signer, err := resolver.keys.Signer(ctx, accountDepositKey(identity,
		bip44SweepPath(identity.CoinType, identity.WalletIndex)))
	if err != nil {
		return ResolvedTronSourceSigner{}, sourceSignerRefusal(err)
	}
	label := tronSweepSignerKeyReferenceLabel
	if identity.Role == SignerRoleTreasury {
		label = tronSweepTreasuryKeyReferenceLabel
	}
	resolved, err := NewResolvedTronSourceSigner(
		signer, accountKeyReference(label, identity), tronSweepSignerKeyVersion)
	if err != nil {
		return ResolvedTronSourceSigner{}, ErrSourceSignerMismatch
	}
	return resolved, nil
}

type solanaDepositKeyResolver struct {
	keys         *solanaoutbound.DepositKeys
	blockchainID uuid.UUID
}

func NewSolanaSourceSignerResolver(
	blockchainID uuid.UUID, keys *solanaoutbound.DepositKeys,
) (SolanaSourceSignerResolver, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("Solana sweep source signer requires a blockchain ID")
	}
	if keys == nil {
		return nil, errors.New("Solana sweep source signer requires deposit keys")
	}
	return solanaDepositKeyResolver{keys: keys, blockchainID: blockchainID}, nil
}

// The key is derived at the identity's index, at SLIP-10's path, and must hold its recorded address.
func (resolver solanaDepositKeyResolver) ResolveSolanaSourceSigner(
	ctx context.Context, identity SourceSignerIdentity,
) (ResolvedSolanaSourceSigner, error) {
	if err := contextRequired(ctx); err != nil {
		return ResolvedSolanaSourceSigner{}, err
	}
	if !validAccountIdentity(identity, resolver.blockchainID, SolanaProfile.CoinType,
		SignerRoleDepositWallet, SignerRoleTreasury) {
		return ResolvedSolanaSourceSigner{}, ErrSourceSignerMismatch
	}
	signer, err := resolver.keys.Signer(ctx, accountDepositKey(identity,
		fmt.Sprintf("m/44'/%d'/0'/0'/%d'", identity.CoinType, identity.WalletIndex)))
	if err != nil {
		return ResolvedSolanaSourceSigner{}, sourceSignerRefusal(err)
	}
	label := solanaSweepSignerKeyReferenceLabel
	if identity.Role == SignerRoleTreasury {
		label = solanaSweepTreasuryKeyReferenceLabel
	}
	resolved, err := NewResolvedSolanaSourceSigner(
		signer, accountKeyReference(label, identity), solanaSweepSignerKeyVersion)
	if err != nil {
		return ResolvedSolanaSourceSigner{}, ErrSourceSignerMismatch
	}
	return resolved, nil
}

type xrplDepositKeyResolver struct {
	keys         *xrploutbound.DepositKeys
	blockchainID uuid.UUID
}

func NewXRPLSourceSignerResolver(
	blockchainID uuid.UUID, keys *xrploutbound.DepositKeys,
) (XRPLSourceSignerResolver, error) {
	if blockchainID == uuid.Nil {
		return nil, errors.New("XRPL sweep source signer requires a blockchain ID")
	}
	if keys == nil {
		return nil, errors.New("XRPL sweep source signer requires deposit keys")
	}
	return xrplDepositKeyResolver{keys: keys, blockchainID: blockchainID}, nil
}

// Deposit-wallet role only: serving a treasury identity would hand out the treasury's key.
func (resolver xrplDepositKeyResolver) ResolveXRPLSourceSigner(
	ctx context.Context, identity SourceSignerIdentity,
) (ResolvedXRPLSourceSigner, error) {
	if err := contextRequired(ctx); err != nil {
		return ResolvedXRPLSourceSigner{}, err
	}
	if !validAccountIdentity(identity, resolver.blockchainID, XRPLProfile.CoinType, SignerRoleDepositWallet) {
		return ResolvedXRPLSourceSigner{}, ErrSourceSignerMismatch
	}
	signer, err := resolver.keys.Signer(ctx, accountDepositKey(identity,
		bip44SweepPath(identity.CoinType, identity.WalletIndex)))
	if err != nil {
		return ResolvedXRPLSourceSigner{}, sourceSignerRefusal(err)
	}
	resolved, err := NewResolvedXRPLSourceSigner(
		signer, accountKeyReference(xrplSweepSignerKeyReferenceLabel, identity), xrplSweepSignerKeyVersion)
	if err != nil {
		return ResolvedXRPLSourceSigner{}, ErrSourceSignerMismatch
	}
	return resolved, nil
}

func contextRequired(ctx context.Context) error {
	if ctx == nil {
		return errors.New("context is required")
	}
	return ctx.Err()
}

// A non-zero EIP-155 chain id means an identity built for an EVM chain.
func validAccountIdentity(
	identity SourceSignerIdentity, blockchainID uuid.UUID, coinType uint32, roles ...SignerRole,
) bool {
	return slices.Contains(roles, identity.Role) &&
		// The treasury is the main wallet, which is index 0 by construction.
		(identity.Role != SignerRoleTreasury || identity.WalletIndex == 0) &&
		identity.BlockchainID != uuid.Nil && identity.BlockchainID == blockchainID &&
		identity.EVMSweepItemID != uuid.Nil && identity.DepositWalletID != uuid.Nil &&
		identity.WalletID != uuid.Nil && identity.WalletMetaID != uuid.Nil &&
		identity.EIP155ChainID == 0 && identity.CoinType == coinType &&
		identity.WalletIndex < firstHardenedSweepBIP32Index &&
		identity.SourceAddress != "" && identity.DerivationPath != ""
}

func accountDepositKey(identity SourceSignerIdentity, path string) outbound.DepositKey {
	return outbound.DepositKey{WalletID: identity.WalletID, DerivationPath: path, Address: identity.SourceAddress}
}

// Lowercase throughout, so every component is a UUID or a number; the account families have no chain id.
func accountKeyReference(label string, identity SourceSignerIdentity) string {
	return fmt.Sprintf("local://%s/%s/%s/%s/%s/%d/%d", label, identity.BlockchainID, identity.DepositWalletID,
		identity.WalletMetaID, identity.WalletID, identity.CoinType, identity.WalletIndex)
}

func bip44SweepPath(coinType, index uint32) string {
	return fmt.Sprintf("m/44'/%d'/0'/0/%d", coinType, index)
}

// A done context stays itself; any other refusal of the key is a mismatch, as the resolvers always answered.
func sourceSignerRefusal(err error) error {
	if errors.Is(err, outbound.ErrDepositKeyMismatch) {
		return ErrSourceSignerMismatch
	}
	return err
}
