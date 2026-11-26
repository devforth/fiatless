package provisioning

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/ethereum/go-ethereum/common"
	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/dbclock"
	"fiatless/internal/models"
	tronaddress "fiatless/pkg/blockchains/tron/address"
	"fiatless/pkg/utils"
)

// Immutable by trigger: the first start writes it from the seed, and a later seed that derives another treasury
// halts the network instead of signing for funds it does not hold.
type SignerBinding struct {
	// The custody system, not the chain: "local" (in-process mnemonic) or a KMS identifier.
	Profile          string
	DerivationScheme string
	CoinType         uint32
	// Must describe each other so an audit can re-derive and compare.
	MainAddress        string
	MainDerivationPath string
	ChangeReason       string
}

// A network whose bound treasury this process's seed does not derive. It keeps crediting the addresses it knows and
// issues none, pays nothing and sweeps nothing until the seed that derives Bound returns.
type TreasuryHalt struct {
	BlockchainID uuid.UUID
	// CAIP-2, as /readyz names networks.
	Network        string
	Bound, Derived string
	// What this seed derives, field for field: the binding a re-bind writes.
	Configured SignerBinding
	// Each field that differs, or why no seed derives Bound.
	Reason error
}

func (h *TreasuryHalt) Error() string { return h.Reason.Error() }
func (h *TreasuryHalt) Unwrap() error { return h.Reason }

// What a seed derives for one network's treasury, the settings it was read from, and how its family spells an
// address, so a copy that fails its own checksum is named as a typo.
type DerivedTreasury struct {
	Binding  SignerBinding
	Settings string
	Check    func(address string) error
}

var (
	signerProfileShape = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
	signerSchemeShape  = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,31}$`)
)

// Usually a changed mnemonic; continuing would issue deposit addresses nobody holds keys for.
var ErrSignerBindingMismatch = errors.New(
	"signer binding does not match this deployment's custody identity")

// Not a mismatch: no seed derives an address that fails its own checksum, so no seed can fix it.
var ErrSignerAddressMistyped = errors.New("the bound treasury address was mistyped when bound; no seed derives it")

// An EVM address as derivation spells it: 0x and EIP-55 mixed case.
func CheckEVMAddress(address string) error {
	if !strings.HasPrefix(address, "0x") || !common.IsHexAddress(address) {
		return fmt.Errorf("%q is not a 0x-prefixed 20-byte hex address", address)
	}
	if common.HexToAddress(address).Hex() != address {
		return fmt.Errorf("%q fails its EIP-55 checksum (an EVM address is written in the mixed case a wallet "+
			"displays)", address)
	}
	return nil
}

// A Tron account address as derivation spells it: canonical Base58Check with the 0x41 prefix.
func CheckTronAddress(address string) error {
	parsed, err := tronaddress.NewTronAddressFromBase58(address)
	if err != nil {
		return fmt.Errorf("%q fails its Base58Check checksum (%v)", address, err)
	}
	if parsed.String() != address {
		return fmt.Errorf("%q is not a Tron account address", address)
	}
	return nil
}

// The row is immutable, so only a database that has taken no deposit can start over.
func MistypedBinding(blockchainID uuid.UUID, cause error) error {
	return fmt.Errorf("%w: blockchain %s, bound address %v. Before this deployment takes any deposit, recreate "+
		"the launch database and bind the treasury with fiatless bind-treasury; never edit the row (see "+
		"docs/runbooks/signer-binding-provisioning.md)", ErrSignerAddressMistyped, blockchainID, cause)
}

func (binding SignerBinding) validate() error {
	if !signerProfileShape.MatchString(binding.Profile) {
		return fmt.Errorf("signer profile %q is not a valid profile identifier", binding.Profile)
	}
	if !signerSchemeShape.MatchString(binding.DerivationScheme) {
		return fmt.Errorf("derivation scheme %q is not valid", binding.DerivationScheme)
	}
	if binding.CoinType >= 1<<31 {
		return fmt.Errorf("SLIP-44 coin type %d is out of range", binding.CoinType)
	}
	if strings.TrimSpace(binding.MainAddress) == "" {
		return errors.New("signer binding requires a main address")
	}
	if strings.TrimSpace(binding.MainDerivationPath) == "" {
		return errors.New("signer binding requires the derivation path that produced the main address")
	}
	if strings.TrimSpace(binding.ChangeReason) == "" {
		return errors.New("signer binding requires an audit reason")
	}
	return nil
}

// The halt for a stored binding this seed does not derive; nil when none is stored yet or it is this seed's.
func TreasuryHaltFor(
	ctx context.Context, db *gorm.DB, blockchainID uuid.UUID, configured SignerBinding,
) (*TreasuryHalt, error) {
	if db == nil {
		return nil, errors.New("comparing a treasury binding requires a database")
	}
	var stored []models.ChainSignerBinding
	if err := db.WithContext(ctx).Where("blockchain_id = ?", blockchainID).Limit(1).Find(&stored).Error; err != nil {
		return nil, fmt.Errorf("load signer binding: %w", err)
	}
	if len(stored) == 0 {
		return nil, nil
	}
	if err := verifySignerBinding(stored[0], configured, blockchainID); err != nil {
		return &TreasuryHalt{BlockchainID: blockchainID, Bound: stored[0].MainAddress,
			Derived: strings.TrimSpace(configured.MainAddress), Configured: configured, Reason: err}, nil
	}
	return nil, nil
}

// A differing row is refused, never overwritten; a missing one is written from the seed, in both modes.
func seedSignerBinding(
	tx *gorm.DB, blockchainID uuid.UUID, binding *SignerBinding, owner string,
) error {
	if binding == nil {
		// Deposit-only; EVM provisions its own binding elsewhere.
		return nil
	}
	if err := binding.validate(); err != nil {
		return fmt.Errorf("invalid signer binding: %w", err)
	}

	var existing models.ChainSignerBinding
	err := tx.Where("blockchain_id = ?", blockchainID).First(&existing).Error
	if err == nil {
		return verifySignerBinding(existing, *binding, blockchainID)
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return fmt.Errorf("load signer binding: %w", err)
	}

	// Database time: a CHECK compares activated_at to the server-defaulted created_at.
	databaseNow, err := dbclock.Transaction(tx)
	if err != nil {
		return fmt.Errorf("read database time for signer activation: %w", err)
	}

	row := models.ChainSignerBinding{
		BlockchainID:       blockchainID,
		SignerProfile:      binding.Profile,
		DerivationScheme:   binding.DerivationScheme,
		CoinType:           int64(binding.CoinType),
		MainAddress:        strings.TrimSpace(binding.MainAddress),
		MainDerivationPath: strings.TrimSpace(binding.MainDerivationPath),
		ActivatedAt:        databaseNow,
		CreatedBy:          firstNonBlank(owner, defaultOwner) + ":first-start",
		ChangeReason:       binding.ChangeReason,
		CreatedAt:          databaseNow,
	}
	if err := tx.Omit("Blockchain").Create(&row).Error; err != nil {
		return fmt.Errorf("activate signer binding for %s: %w", blockchainID, err)
	}
	return nil
}

// Not address alone: profile and scheme identify the key material. Addresses compare exactly.
func verifySignerBinding(
	stored models.ChainSignerBinding, configured SignerBinding, blockchainID uuid.UUID,
) error {
	var drift []string
	if stored.SignerProfile != configured.Profile {
		drift = append(drift, fmt.Sprintf(
			"profile %q != configured %q", stored.SignerProfile, configured.Profile))
	}
	if stored.DerivationScheme != configured.DerivationScheme {
		drift = append(drift, fmt.Sprintf(
			"scheme %q != configured %q", stored.DerivationScheme, configured.DerivationScheme))
	}
	if stored.CoinType != int64(configured.CoinType) {
		drift = append(drift, fmt.Sprintf(
			"coin type %d != configured %d", stored.CoinType, configured.CoinType))
	}
	if stored.MainAddress != strings.TrimSpace(configured.MainAddress) {
		drift = append(drift, fmt.Sprintf(
			"main address %q != configured %q", stored.MainAddress, configured.MainAddress))
	}
	if stored.MainDerivationPath != strings.TrimSpace(configured.MainDerivationPath) {
		drift = append(drift, fmt.Sprintf(
			"derivation path %q != configured %q",
			stored.MainDerivationPath, configured.MainDerivationPath))
	}
	if len(drift) > 0 {
		if uint32(stored.CoinType) == utils.TronCoinType {
			if err := CheckTronAddress(stored.MainAddress); err != nil {
				return MistypedBinding(blockchainID, err)
			}
		}
		return fmt.Errorf(
			"%w: blockchain %s is bound to a different custody identity (%s). The stored "+
				"binding is where this network's funds actually are; it is immutable and "+
				"must not be edited. The running configuration cannot sign for it, so the "+
				"network credits only the addresses it knows and issues none, pays nothing "+
				"and sweeps nothing until the seed that derives it returns",
			ErrSignerBindingMismatch, blockchainID, strings.Join(drift, "; "))
	}
	return nil
}
