// Package withdrawaldestination validates and canonicalizes external withdrawal
// destinations without persistence, network I/O, or HTTP concerns.
package withdrawaldestination

import (
	"errors"
	"fmt"
	"math"
	"strconv"
	"strings"

	"fiatless/internal/models"
)

// AddressType describes the validated ledger address encoding. It is not the
// API destination.type discriminator (address, wallet_owner, token_account),
// which remains unchanged in persistence.
type AddressType string

const (
	AddressTypeBitcoinP2PKH  AddressType = "p2pkh"
	AddressTypeBitcoinP2SH   AddressType = "p2sh"
	AddressTypeBitcoinBech32 AddressType = "bech32"
	AddressTypeBitcoinP2TR   AddressType = "p2tr"
	AddressTypeEVMHex        AddressType = "evm_hex"
	AddressTypeTronBase58    AddressType = "tron_base58check"
	AddressTypeSolanaBase58  AddressType = "solana_base58"
	AddressTypeXRPLClassic   AddressType = "xrpl_classic"
)

// EVMChecksumPolicy controls how EIP-55 casing is enforced. The zero value is
// deliberately the safer checksum-required policy.
type EVMChecksumPolicy uint8

const (
	// EVMChecksumRequired accepts only the exact EIP-55 representation.
	EVMChecksumRequired EVMChecksumPolicy = iota
	// EVMChecksumWhenMixed permits wholly lowercase or uppercase input, but any
	// mixed-case input must carry a valid EIP-55 checksum.
	EVMChecksumWhenMixed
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
	ErrTagRequired          = errors.New("destination tag is required")
	ErrInvalidTag           = errors.New("invalid destination tag")
	ErrMemoNotAllowed       = errors.New("destination memo is not supported")
)

func allZero(value []byte) bool {
	for _, item := range value {
		if item != 0 {
			return false
		}
	}
	return len(value) > 0
}

// Config is the complete, already-loaded policy input for one withdrawal.
// ChainCode and Network come from the selected blockchain row; AssetStandard
// and DestinationType come from the selected asset and request respectively.
//
// Ethereum, BSC, and strict evm-<positive-int64> dynamic chain codes share the
// EVM codec. EVMChecksumPolicy defaults to checksum-required. Memo is carried
// so v1 can reject it fail-closed until a chain worker implements its exact
// byte encoding and signing semantics.
type Config struct {
	ChainCode                 string
	Network                   models.BlockchainNetwork
	AssetStandard             models.AssetStandard
	DestinationType           models.WithdrawalDestinationType
	Address                   string
	Tag                       *int64
	Memo                      *string
	EVMChecksumPolicy         EVMChecksumPolicy
	RequireXRPLDestinationTag bool
}

// Result is the canonical signer input. Tag and Memo, when supported, are
// copied so caller-owned pointers cannot mutate a validated result. Memo is
// always nil in v1 because no chain-specific memo encoder is implemented yet.
type Result struct {
	CanonicalAddress string
	AddressType      AddressType
	Tag              *int64
	Memo             *string
}

type family uint8

const (
	familyBitcoin family = iota
	familyEVM
	familyTron
	familySolana
	familyXRPL
)

// Validate checks chain/network/asset compatibility and returns a canonical
// ledger destination. It performs no RPC lookup: Solana token-account owner,
// mint, and program checks remain a required preflight before signing.
func Validate(config Config) (Result, error) {
	chainFamily, err := validateConfig(config)
	if err != nil {
		return Result{}, err
	}
	if config.Address == "" {
		return Result{}, fmt.Errorf("%w: empty value", ErrInvalidAddress)
	}
	if config.Memo != nil {
		return Result{}, ErrMemoNotAllowed
	}
	if err := validateDestinationType(chainFamily, config.AssetStandard, config.DestinationType); err != nil {
		return Result{}, err
	}
	if chainFamily != familyXRPL && config.Tag != nil {
		return Result{}, ErrTagNotAllowed
	}
	if chainFamily == familyXRPL {
		if config.Tag == nil && config.RequireXRPLDestinationTag {
			return Result{}, ErrTagRequired
		}
		if config.Tag != nil && (*config.Tag < 0 || *config.Tag > math.MaxUint32) {
			return Result{}, fmt.Errorf("%w: expected an unsigned 32-bit integer", ErrInvalidTag)
		}
	}

	var (
		canonical string
		kind      AddressType
	)
	switch chainFamily {
	case familyBitcoin:
		canonical, kind, err = validateBitcoin(config.Address, models.BitcoinNetwork(config.Network))
	case familyEVM:
		canonical, err = validateEVM(config.Address, config.EVMChecksumPolicy)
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

	result := Result{CanonicalAddress: canonical, AddressType: kind}
	if config.Tag != nil {
		tag := *config.Tag
		result.Tag = &tag
	}
	return result, nil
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
	if config.RequireXRPLDestinationTag && chainFamily != familyXRPL {
		return 0, fmt.Errorf("%w: XRPL tag policy configured for %q", ErrInvalidConfiguration, config.ChainCode)
	}
	if chainFamily == familyEVM {
		if config.EVMChecksumPolicy != EVMChecksumRequired && config.EVMChecksumPolicy != EVMChecksumWhenMixed {
			return 0, fmt.Errorf("%w: unsupported EVM checksum policy %d", ErrInvalidConfiguration, config.EVMChecksumPolicy)
		}
	} else if config.EVMChecksumPolicy != EVMChecksumRequired {
		return 0, fmt.Errorf("%w: EVM checksum policy configured for %q", ErrInvalidConfiguration, config.ChainCode)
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
		// TRC-10 remains representable in storage but is not an enabled v1
		// withdrawal standard.
		allowedStandard = standard == models.AssetStandardNative || standard == models.AssetStandardTronTRC20
		allowedType = destinationType == models.WithdrawalDestinationAddress
	case familySolana:
		switch standard {
		case models.AssetStandardNative:
			allowedStandard = true
			allowedType = destinationType == models.WithdrawalDestinationAddress
		case models.AssetStandardSolanaSPL, models.AssetStandardSolanaToken2022:
			allowedStandard = true
			// v1 Solana destinations are OWNER addresses only. Outbound derives
			// the associated token account itself and validates its program,
			// mint, owner and frozen state before signing; an address that is
			// already a token account would be taken as an owner seed and the
			// money would leave for an account nobody named. The database
			// refuses such a row (migration 67); refusing it here is what makes
			// that a 4xx the caller can act on rather than a failed insert.
			allowedType = destinationType == models.WithdrawalDestinationWalletOwner
		}
	case familyXRPL:
		allowedStandard = standard == models.AssetStandardNative || standard == models.AssetStandardXRPLIssued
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
