package chains

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"strings"

	"fiatless/internal/evmsweep"
	ethwallet "fiatless/pkg/blockchains/ethereum/utils/wallet"
	"fiatless/pkg/registry"
	keywallet "fiatless/pkg/wallet"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

const (
	// evmSweepSignerKeyReferenceLabel is the first path component of the
	// structured local:// key reference. The reference must satisfy
	// evmsweep.NewResolvedSourceSigner's secret-free scheme://path grammar.
	evmSweepSignerKeyReferenceLabel = "evm-deposit-wallet-v1"
	// A treasury signing is attributed to the treasury, never to the deposit
	// wallet whose item it serves. Reusing the deposit label would permanently
	// record a treasury spend against a customer's wallet.
	evmSweepTreasuryKeyReferenceLabel = "evm-treasury-wallet-v1"
	// evmSweepSignerKeyVersion is a single secret-free evidence component
	// (no scheme, no separators) identifying the local derivation scheme.
	evmSweepSignerKeyVersion = "evm-address-v1"
	firstHardenedBIP32Index  = uint32(1 << 31)
)

type registryEVMSweepSourceSignerResolver struct {
	manager       registry.EVMWalletManager
	keyGenerator  keywallet.KeyGenerator
	blockchainID  uuid.UUID
	eip155ChainID int64
	coinType      uint32
}

var _ evmsweep.SourceSignerResolver = (*registryEVMSweepSourceSignerResolver)(nil)

func (registryEVMSweepSourceSignerResolver) String() string {
	return "registryEVMSweepSourceSignerResolver{redacted}"
}

func (registryEVMSweepSourceSignerResolver) GoString() string {
	return "registryEVMSweepSourceSignerResolver{redacted}"
}

func (registryEVMSweepSourceSignerResolver) MarshalJSON() ([]byte, error) {
	return []byte(`{"type":"registryEVMSweepSourceSignerResolver","redacted":true}`), nil
}

// newRegistryEVMSweepSourceSignerResolver builds the local custody adapter
// without composing an execution worker. The key generator independently
// re-derives the exact frozen index; the registry manager then proves that the
// same address remains in the admitted wallet namespace.
func newRegistryEVMSweepSourceSignerResolver(
	manager registry.EVMWalletManager,
	keyGenerator keywallet.KeyGenerator,
	eip155ChainID int64,
	coinType uint32,
) (*registryEVMSweepSourceSignerResolver, error) {
	if nilEVMSweepResolverDependency(manager) {
		return nil, errors.New("EVM sweep source signer manager is required")
	}
	if nilEVMSweepResolverDependency(keyGenerator) {
		return nil, errors.New("EVM sweep source signer key generator is required")
	}
	blockchainID := manager.GetBlockchainID()
	if blockchainID == uuid.Nil {
		return nil, errors.New("EVM sweep source signer manager requires a blockchain ID")
	}
	if eip155ChainID <= 0 {
		return nil, errors.New("EVM sweep source signer requires a positive EIP-155 chain ID")
	}
	if coinType >= firstHardenedBIP32Index {
		return nil, errors.New("EVM sweep source signer coin type is outside the BIP-44 range")
	}
	if keyGenerator.GetDerivationPath(coinType, 0, 0, 0) !=
		fmt.Sprintf("m/44'/%d'/0'/0/0", coinType) {
		return nil, errors.New("EVM sweep source signer requires an exact BIP-44 key generator")
	}
	return &registryEVMSweepSourceSignerResolver{
		manager: manager, keyGenerator: keyGenerator, blockchainID: blockchainID,
		eip155ChainID: eip155ChainID, coinType: coinType,
	}, nil
}

func (resolver *registryEVMSweepSourceSignerResolver) ResolveSourceSigner(
	ctx context.Context,
	identity evmsweep.SourceSignerIdentity,
) (evmsweep.ResolvedSourceSigner, error) {
	if ctx == nil || !resolver.validIdentity(identity) {
		return evmsweep.ResolvedSourceSigner{}, evmsweep.ErrInvalidSourceSignerIdentity
	}
	if err := ctx.Err(); err != nil {
		return evmsweep.ResolvedSourceSigner{}, err
	}

	source := common.HexToAddress(identity.SourceAddress)
	lookupAddress := source.Hex()
	managerSigner, lookupErr := resolver.manager.GetWallet(lookupAddress)
	if err := ctx.Err(); err != nil {
		return evmsweep.ResolvedSourceSigner{}, err
	}
	if lookupErr != nil || managerSigner == nil || managerSigner.PrivateKey == nil {
		return evmsweep.ResolvedSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	managerAddress := managerSigner.GetAddress()
	if managerAddress == nil || *managerAddress == (common.Address{}) ||
		*managerAddress != source || managerAddress.Hex() != lookupAddress {
		return evmsweep.ResolvedSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	privateKey, derivationErr := resolver.keyGenerator.CreatePrivateKey(
		resolver.coinType, 0, 0, identity.WalletIndex,
	)
	if err := ctx.Err(); err != nil {
		return evmsweep.ResolvedSourceSigner{}, err
	}
	if derivationErr != nil || privateKey == nil {
		return evmsweep.ResolvedSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	derivedSigner := ethwallet.NewEthereumWallet(privateKey, nil)
	derivedAddress := derivedSigner.GetAddress()
	if derivedAddress == nil || *derivedAddress == (common.Address{}) ||
		*derivedAddress != source || *derivedAddress != *managerAddress ||
		derivedAddress.Hex() != lookupAddress {
		return evmsweep.ResolvedSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}

	label := evmSweepSignerKeyReferenceLabel
	if identity.Role == evmsweep.SignerRoleTreasury {
		label = evmSweepTreasuryKeyReferenceLabel
	}
	reference := fmt.Sprintf(
		"local://%s/%s/%d/%s/%s/%s/%s/%d/%d",
		label,
		identity.BlockchainID,
		identity.EIP155ChainID,
		identity.ProjectID,
		identity.DepositWalletID,
		identity.WalletMetaID,
		identity.WalletID,
		resolver.coinType,
		identity.WalletIndex,
	)
	resolved, err := evmsweep.NewResolvedSourceSigner(
		derivedSigner, reference, evmSweepSignerKeyVersion,
	)
	if err != nil {
		return evmsweep.ResolvedSourceSigner{}, evmsweep.ErrSourceSignerMismatch
	}
	return resolved, nil
}

func (resolver *registryEVMSweepSourceSignerResolver) validIdentity(
	identity evmsweep.SourceSignerIdentity,
) bool {
	if resolver == nil ||
		!validEVMSweepSignerRole(identity.Role) ||
		// The treasury is the main wallet, which is index 0 by construction.
		(identity.Role == evmsweep.SignerRoleTreasury && identity.WalletIndex != 0) ||
		nilEVMSweepResolverDependency(resolver.manager) ||
		nilEVMSweepResolverDependency(resolver.keyGenerator) ||
		resolver.manager.GetBlockchainID() != resolver.blockchainID ||
		identity.ProjectID == uuid.Nil ||
		identity.BlockchainID == uuid.Nil ||
		identity.BlockchainID != resolver.blockchainID ||
		identity.EVMSweepItemID == uuid.Nil ||
		identity.DepositWalletID == uuid.Nil ||
		identity.WalletID == uuid.Nil ||
		identity.WalletMetaID == uuid.Nil ||
		identity.EIP155ChainID != resolver.eip155ChainID ||
		identity.CoinType != resolver.coinType ||
		identity.WalletIndex >= firstHardenedBIP32Index ||
		!canonicalLowerNonzeroEVMSource(identity.SourceAddress) {
		return false
	}
	expectedPath := fmt.Sprintf(
		"m/44'/%d'/0'/0/%d",
		resolver.coinType,
		identity.WalletIndex,
	)
	return identity.DerivationPath == expectedPath &&
		resolver.keyGenerator.GetDerivationPath(
			resolver.coinType, 0, 0, identity.WalletIndex,
		) == expectedPath
}

// validEVMSweepSignerRole refuses the zero role. An unset role would otherwise
// resolve as a deposit-wallet signing and the distinction would never fire.
func validEVMSweepSignerRole(role evmsweep.SignerRole) bool {
	return role == evmsweep.SignerRoleDepositWallet ||
		role == evmsweep.SignerRoleTreasury
}

func nilEVMSweepResolverDependency(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map,
		reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}

func canonicalLowerNonzeroEVMSource(source string) bool {
	if len(source) != 42 || !strings.HasPrefix(source, "0x") ||
		source != strings.ToLower(source) || !common.IsHexAddress(source) {
		return false
	}
	return common.HexToAddress(source) != (common.Address{})
}
