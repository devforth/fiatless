package provisioning

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"time"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/models"
)

// SignerBinding is the custody identity a network signs with: which key
// namespace produced its treasury address, and what that address is.
//
// # Why this has to be provisioned rather than inferred
//
// chain_signer_bindings is an INNER JOIN in withdrawal admission on Tron,
// Bitcoin, Solana and XRPL, and in Bitcoin's treasury UTXO ingestion. Without a
// row, every withdrawal on those chains fails as "not admitted" — the same
// error an allowlist miss produces, so the operator is sent to look at asset
// configuration for a custody problem.
//
// It is also IMMUTABLE by trigger and keyed on blockchain_id. Writing it is a
// one-way door: a wrong address permanently binds the network to funds this
// deployment may not control, and the only recovery is a new blockchain UUID.
// That is why mainnet refuses to auto-activate one.
type SignerBinding struct {
	// Profile names the custody system, not the chain — "local" for an
	// in-process mnemonic, or a KMS identifier.
	Profile string
	// DerivationScheme is the BIP the path follows: bip44, bip84, bip86.
	// Bitcoin's varies with the address type, which is why it is a parameter
	// rather than a constant.
	DerivationScheme string
	// CoinType is the SLIP-44 number the path was derived under.
	CoinType uint32
	// MainAddress and MainDerivationPath must DESCRIBE EACH OTHER: the path is
	// what produced the address. They are recorded together so a later audit can
	// re-derive and compare.
	MainAddress        string
	MainDerivationPath string
	// Mainnet switches off auto-activation. A production custody binding is a
	// reviewed, deliberate act, not something a process does because it booted.
	Mainnet bool
	// ChangeReason is audit evidence and is required by the schema.
	ChangeReason string
}

var (
	signerProfileShape = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,99}$`)
	signerSchemeShape  = regexp.MustCompile(`^[a-z][a-z0-9._-]{0,31}$`)
)

// ErrSignerBindingRequired means a mainnet network has no custody binding and
// this process will not invent one.
var ErrSignerBindingRequired = errors.New(
	"mainnet network requires an explicitly provisioned signer binding")

// ErrSignerBindingMismatch means a binding exists but does not describe the
// custody identity this process is configured with.
//
// This is the alarm that matters most. The usual cause is a changed mnemonic:
// the recorded address is where the funds actually are, and the running process
// would sign for somewhere else. Continuing would issue deposit addresses
// nobody holds keys for.
var ErrSignerBindingMismatch = errors.New(
	"signer binding does not match this deployment's custody identity")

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

// seedSignerBinding verifies an existing custody binding, or activates one on a
// non-mainnet network.
//
// The three outcomes are deliberately different:
//
//   - A matching row: nothing to do. This is every restart after the first.
//   - A DIFFERING row: refuse loudly. Never overwrite — the trigger would
//     reject it anyway, and the row is the record of where funds actually are.
//   - No row: activate on testnet, refuse on mainnet.
func seedSignerBinding(
	tx *gorm.DB, blockchainID uuid.UUID, binding *SignerBinding, owner string,
) error {
	if binding == nil {
		// A network that supplies no custody identity is deposit-only as far as
		// this seeder is concerned. It is not an error: EVM provisions its own
		// binding through the dynamic-network path.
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

	if binding.Mainnet {
		return fmt.Errorf(
			"%w: blockchain %s has no chain_signer_bindings row. Provision one from a "+
				"reviewed custody identity before enabling withdrawals; see "+
				"docs/runbooks/signer-binding-provisioning.md",
			ErrSignerBindingRequired, blockchainID)
	}

	// Database time, not the process clock. The schema requires
	// activated_at >= created_at, and created_at defaults to the server's
	// CURRENT_TIMESTAMP — an app clock running a second behind writes a row the
	// CHECK refuses, intermittently and only under clock skew.
	var databaseNow time.Time
	if err := tx.Raw("SELECT CURRENT_TIMESTAMP").Row().Scan(&databaseNow); err != nil {
		return fmt.Errorf("read database time for signer activation: %w", err)
	}
	databaseNow = databaseNow.UTC()

	row := models.ChainSignerBinding{
		BlockchainID:       blockchainID,
		SignerProfile:      binding.Profile,
		DerivationScheme:   binding.DerivationScheme,
		CoinType:           int64(binding.CoinType),
		MainAddress:        strings.TrimSpace(binding.MainAddress),
		MainDerivationPath: strings.TrimSpace(binding.MainDerivationPath),
		ActivatedAt:        databaseNow,
		CreatedBy:          firstNonBlank(owner, defaultOwner) + ":testnet-auto",
		ChangeReason:       binding.ChangeReason,
		CreatedAt:          databaseNow,
	}
	if err := tx.Omit("Blockchain").Create(&row).Error; err != nil {
		return fmt.Errorf("activate signer binding for %s: %w", blockchainID, err)
	}
	return nil
}

// verifySignerBinding compares a stored binding field by field.
//
// Every field is compared, including the ones that look cosmetic. The profile
// and scheme identify which key material produced the address; a deployment
// that switched from an in-process mnemonic to a KMS would derive the same
// address only by coincidence, and a silent match on address alone would hide
// that the custody model changed.
//
// Addresses are compared EXACTLY. base58check, bech32 and base58 are all case
// significant, and only EVM hex is safely foldable — folding here would let two
// spellings of one identity both "match".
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
		return fmt.Errorf(
			"%w: blockchain %s is bound to a different custody identity (%s). The stored "+
				"binding is where this network's funds actually are; it is immutable and "+
				"must not be edited. If the wallet mnemonic changed, the running "+
				"configuration cannot sign for existing deposits",
			ErrSignerBindingMismatch, blockchainID, strings.Join(drift, "; "))
	}
	return nil
}
