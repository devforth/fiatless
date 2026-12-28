package withdrawaldestination

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

// The ledger address encoding, not the API destination.type discriminator.
type AddressType string

const (
	AddressTypeBitcoinP2PKH  AddressType = "p2pkh"
	AddressTypeBitcoinP2SH   AddressType = "p2sh"
	AddressTypeBitcoinBech32 AddressType = "bech32"
	AddressTypeBitcoinP2WSH  AddressType = "p2wsh"
	AddressTypeBitcoinP2TR   AddressType = "p2tr"
	AddressTypeEVMHex        AddressType = "evm_hex"
	AddressTypeTronBase58    AddressType = "tron_base58check"
	AddressTypeSolanaBase58  AddressType = "solana_base58"
	AddressTypeXRPLClassic   AddressType = "xrpl_classic"
)

var (
	ErrInvalidConfiguration = errors.New("invalid withdrawal destination configuration")
	ErrUnsupportedChain     = errors.New("unsupported withdrawal destination chain")
	ErrInvalidAddress       = errors.New("invalid withdrawal destination address")
	ErrWrongNetwork         = errors.New("withdrawal destination is for a different network")
	ErrUnsupportedType      = errors.New("unsupported withdrawal destination address type")
	ErrInvalidChecksum      = errors.New("invalid withdrawal destination checksum")
	ErrUnsafeDestination    = errors.New("unsafe withdrawal destination")
	ErrAssetNotAllowed      = errors.New("asset standard is not allowed on this chain")
	ErrDestinationType      = errors.New("destination type is not allowed for this asset")
	ErrTagNotAllowed        = errors.New("destination tag is not allowed for this chain")
	ErrInvalidTag           = errors.New("invalid destination tag")
)

// Field names the member of a request's destination that a refusal of Validate is about.
func Field(err error) string {
	switch {
	case errors.Is(err, ErrTagNotAllowed), errors.Is(err, ErrInvalidTag):
		return "destination.tag"
	case errors.Is(err, ErrInvalidAddress), errors.Is(err, ErrWrongNetwork),
		errors.Is(err, ErrUnsupportedType), errors.Is(err, ErrInvalidChecksum),
		errors.Is(err, ErrUnsafeDestination):
		return "destination.address"
	default:
		return "destination"
	}
}

func allZero(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return len(value) > 0
}

type Config struct {
	ChainCode       string
	Network         models.BlockchainNetwork
	AssetStandard   models.AssetStandard
	DestinationType models.WithdrawalDestinationType
	Address         string
	Tag             *int64
}

type Result struct {
	CanonicalAddress string
	AddressType      AddressType
	Tag              *int64
	// Bitcoin only: the output script, whose dust limit bounds the amount.
	ScriptPubKey []byte
}

type family uint8

const (
	familyBitcoin family = iota
	familyEVM
	familyTron
	familySolana
	familyXRPL
)

// No RPC lookups: the Solana owner, mint and program checks remain a required preflight before signing.
func Validate(config Config) (Result, error) {
	chainFamily, err := validateConfig(config)
	if err != nil {
		return Result{}, err
	}
	if config.Address == "" {
		return Result{}, fmt.Errorf("%w: empty value", ErrInvalidAddress)
	}
	if err := validateDestinationType(chainFamily, config.AssetStandard, config.DestinationType); err != nil {
		return Result{}, err
	}
	if chainFamily != familyXRPL && config.Tag != nil {
		return Result{}, ErrTagNotAllowed
	}
	if chainFamily == familyXRPL {
		if config.Tag != nil && (*config.Tag < 0 || *config.Tag > math.MaxUint32) {
			return Result{}, fmt.Errorf("%w: expected an unsigned 32-bit integer", ErrInvalidTag)
		}
	}

	var (
		canonical string
		kind      AddressType
		script    []byte
	)
	switch chainFamily {
	case familyBitcoin:
		canonical, kind, script, err = validateBitcoin(config.Address, models.BitcoinNetwork(config.Network))
	case familyEVM:
		canonical, err = validateEVM(config.Address)
		kind = AddressTypeEVMHex
	case familyTron:
		canonical, err = validateTron(config.Address)
		kind = AddressTypeTronBase58
	case familySolana:
		canonical, err = validateSolana(config.Address)
		kind = AddressTypeSolanaBase58
	case familyXRPL:
		canonical, err = validateXRPL(config.Address)
		kind = AddressTypeXRPLClassic
	default:
		panic("validated family has no validator")
	}
	if err != nil {
		return Result{}, err
	}

	result := Result{CanonicalAddress: canonical, AddressType: kind, ScriptPubKey: script}
	if config.Tag != nil {
		tag := *config.Tag
		result.Tag = &tag
	}
	return result, nil
}

// The one destination type an asset takes: a Solana token pays its owner's address, whose token account outbound
// derives; every other asset pays the address itself.
func DestinationTypeFor(standard models.AssetStandard) models.WithdrawalDestinationType {
	if standard == models.AssetStandardSolanaSPL || standard == models.AssetStandardSolanaToken2022 {
		return models.WithdrawalDestinationWalletOwner
	}
	return models.WithdrawalDestinationAddress
}

// Only the EVM lane prices a payout by its fee_policy; every other family pays its one fee.
func TakesFeePolicy(chainCode string) bool {
	chainFamily, err := resolveFamily(chainCode)
	return err == nil && chainFamily == familyEVM
}

func validateConfig(config Config) (family, error) {
	chainFamily, err := resolveFamily(config.ChainCode)
	if err != nil {
		return 0, err
	}
	if !config.AssetStandard.Valid() {
		return 0, fmt.Errorf("%w: unknown asset standard %q", ErrInvalidConfiguration, config.AssetStandard)
	}
	if !config.DestinationType.Valid() {
		return 0, fmt.Errorf("%w: %q", ErrDestinationType, config.DestinationType)
	}
	if err := validateNetwork(config.ChainCode, chainFamily, config.Network); err != nil {
		return 0, err
	}
	return chainFamily, nil
}

func resolveFamily(chainCode string) (family, error) {
	switch chainCode {
	case "bitcoin":
		return familyBitcoin, nil
	case "ethereum", "bsc":
		return familyEVM, nil
	case "tron":
		return familyTron, nil
	case "solana":
		return familySolana, nil
	case "xrpl":
		return familyXRPL, nil
	default:
		if validDynamicEVMCode(chainCode) {
			return familyEVM, nil
		}
		return 0, fmt.Errorf("%w: %q", ErrUnsupportedChain, chainCode)
	}
}

func validDynamicEVMCode(chainCode string) bool {
	digits, ok := strings.CutPrefix(chainCode, "evm-")
	if !ok || digits == "" || digits[0] == '0' {
		return false
	}
	for _, digit := range digits {
		if digit < '0' || digit > '9' {
			return false
		}
	}
	chainID, err := strconv.ParseInt(digits, 10, 64)
	return err == nil && chainID > 0
}

func validateNetwork(chainCode string, chainFamily family, network models.BlockchainNetwork) error {
	valid := false
	switch chainCode {
	case "bitcoin":
		valid = network == models.BlockchainNetwork(models.BitcoinMainnet) || network == models.BlockchainNetwork(models.BitcoinSignet)
	case "ethereum":
		valid = network == models.BlockchainNetwork(models.EthereumMainnet) || network == models.BlockchainNetwork(models.EthereumTestnetSepolia)
	case "bsc":
		valid = network == models.BlockchainNetwork(models.BSCMainnet) || network == models.BlockchainNetwork(models.BSCTestnet)
	case "tron":
		valid = network == models.BlockchainNetwork(models.TronMainnet) || network == models.BlockchainNetwork(models.TronTestnetNile)
	case "solana":
		valid = network == models.BlockchainNetwork(models.SolanaMainnet) || network == models.BlockchainNetwork(models.SolanaDevnet)
	case "xrpl":
		valid = network == models.BlockchainNetwork(models.XRPLMainnet) || network == models.BlockchainNetwork(models.XRPLTestnet)
	default:
		valid = chainFamily == familyEVM && validDynamicEVMCode(chainCode) && network == "EVM"
	}
	if !valid {
		return fmt.Errorf("%w: network %q does not match chain %q", ErrInvalidConfiguration, network, chainCode)
	}
	return nil
}

func validateDestinationType(chainFamily family, standard models.AssetStandard, destinationType models.WithdrawalDestinationType) error {
	allowedStandard := false
	allowedType := false
	switch chainFamily {
	case familyBitcoin:
		allowedStandard = standard == models.AssetStandardNative
		allowedType = destinationType == models.WithdrawalDestinationAddress
	case familyEVM:
		allowedStandard = standard == models.AssetStandardNative || standard == models.AssetStandardEVMERC20
		allowedType = destinationType == models.WithdrawalDestinationAddress
	case familyTron:
		// TRC-10 is representable in storage but not an enabled withdrawal standard.
		allowedStandard = standard == models.AssetStandardNative || standard == models.AssetStandardTronTRC20
		allowedType = destinationType == models.WithdrawalDestinationAddress
	case familySolana:
		switch standard {
		case models.AssetStandardNative:
			allowedStandard = true
			allowedType = destinationType == models.WithdrawalDestinationAddress
		case models.AssetStandardSolanaSPL, models.AssetStandardSolanaToken2022:
			allowedStandard = true
			// Owner addresses only: outbound derives the token account, so a token-account address would be misread as an owner.
			allowedType = destinationType == models.WithdrawalDestinationWalletOwner
		}
	case familyXRPL:
		allowedStandard = standard == models.AssetStandardNative
		allowedType = destinationType == models.WithdrawalDestinationAddress
	}
	if !allowedStandard {
		return fmt.Errorf("%w: %q", ErrAssetNotAllowed, standard)
	}
	if !allowedType {
		return fmt.Errorf("%w: %q for %q", ErrDestinationType, destinationType, standard)
	}
	return nil
}
