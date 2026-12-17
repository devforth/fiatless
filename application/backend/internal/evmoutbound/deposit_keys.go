package evmoutbound

import (
	"context"
	"errors"
	"fmt"
	"reflect"

	ethwallet "github.com/devforth/fiatless/application/backend/internal/blockchains/ethereum/utils/wallet"
	"github.com/devforth/fiatless/application/backend/internal/outbound"
	"github.com/devforth/fiatless/application/backend/internal/registry"
	keywallet "github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
)

const firstHardenedBIP32Index = uint32(1 << 31)

// A network's deposit keys: each re-derived at its recorded path and refused unless the wallet manager and the
// derivation both hold the recorded address.
type DepositKeys struct {
	outbound.Redacted
	manager      registry.EVMWalletManager
	keyGenerator *keywallet.BIPKeyGenerator
	blockchainID uuid.UUID
	coinType     uint32
}

// One deposit wallet's signer, named by its wallet in signed_transaction_intents.
type DepositSigner struct {
	outbound.Redacted
	*ethwallet.EthereumWallet
	reference string
}

func (signer DepositSigner) KeyReference() string { return signer.reference }

func NewDepositKeys(
	manager registry.EVMWalletManager, keyGenerator *keywallet.BIPKeyGenerator, coinType uint32,
) (*DepositKeys, error) {
	if nilDependency(manager) {
		return nil, errors.New("EVM deposit keys require a wallet manager")
	}
	if keyGenerator == nil {
		return nil, errors.New("EVM deposit keys require a key generator")
	}
	blockchainID := manager.GetBlockchainID()
	if blockchainID == uuid.Nil {
		return nil, errors.New("EVM deposit keys require a wallet manager with a blockchain ID")
	}
	if coinType >= firstHardenedBIP32Index {
		return nil, errors.New("EVM deposit key coin type is outside the BIP-44 range")
	}
	if keyGenerator.GetDerivationPath(coinType, 0, 0, 0) != fmt.Sprintf("m/44'/%d'/0'/0/0", coinType) {
		return nil, errors.New("EVM deposit keys require an exact BIP-44 key generator")
	}
	return &DepositKeys{
		manager: manager, keyGenerator: keyGenerator, blockchainID: blockchainID, coinType: coinType,
	}, nil
}

func (keys *DepositKeys) BlockchainID() uuid.UUID { return keys.blockchainID }

func (keys *DepositKeys) CoinType() uint32 { return keys.coinType }

// The address is lowercase hex, as every EVM address is stored.
func (keys *DepositKeys) Signer(ctx context.Context, key outbound.DepositKey) (DepositSigner, error) {
	if ctx == nil || keys == nil || nilDependency(keys.manager) || keys.keyGenerator == nil ||
		keys.manager.GetBlockchainID() != keys.blockchainID || key.WalletID == uuid.Nil ||
		!canonicalLowerAddress(key.Address) {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	index, ok := key.Index(func(index uint32) string {
		return keys.keyGenerator.GetDerivationPath(keys.coinType, 0, 0, index)
	})
	if !ok {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	if err := ctx.Err(); err != nil {
		return DepositSigner{}, err
	}

	source := common.HexToAddress(key.Address)
	lookupAddress := source.Hex()
	managed, lookupErr := keys.manager.GetWallet(lookupAddress)
	if err := ctx.Err(); err != nil {
		return DepositSigner{}, err
	}
	if lookupErr != nil || managed == nil || managed.PrivateKey == nil {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	managedAddress := managed.GetAddress()
	if managedAddress == nil || *managedAddress == (common.Address{}) ||
		*managedAddress != source || managedAddress.Hex() != lookupAddress {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}

	privateKey, derivationErr := keys.keyGenerator.CreatePrivateKey(keys.coinType, 0, 0, index)
	if err := ctx.Err(); err != nil {
		return DepositSigner{}, err
	}
	if derivationErr != nil || privateKey == nil {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	derived := ethwallet.NewEthereumWallet(privateKey)
	derivedAddress := derived.GetAddress()
	if derivedAddress == nil || *derivedAddress == (common.Address{}) ||
		*derivedAddress != source || *derivedAddress != *managedAddress ||
		derivedAddress.Hex() != lookupAddress {
		return DepositSigner{}, outbound.ErrDepositKeyMismatch
	}
	return DepositSigner{EthereumWallet: derived, reference: key.Reference()}, nil
}

func nilDependency(value any) bool {
	if value == nil {
		return true
	}
	reflected := reflect.ValueOf(value)
	switch reflected.Kind() {
	case reflect.Chan, reflect.Func, reflect.Interface, reflect.Map, reflect.Pointer, reflect.Slice:
		return reflected.IsNil()
	default:
		return false
	}
}
