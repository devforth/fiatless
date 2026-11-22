package ops

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"strings"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/pkg/utils"
)

// The binding the server verifies at startup, derived from this process's seed, and the settings it read.
type TreasuryDeriver func(ctx context.Context, blockchainID uuid.UUID) (
	binding provisioning.SignerBinding, settings string, err error)

// Set by main, as SweepPolicyRules is: the chains that derive it import packages whose tests import ops.
var Treasuries TreasuryDeriver

var ErrTreasuryNotDerived = errors.New("the address is not the treasury this environment's seed derives")

type BindTreasuryRequest struct {
	BlockchainID uuid.UUID
	Address      string
	Operator     string
	Reason       string
}

type BoundTreasury struct {
	Network  string
	Binding  provisioning.SignerBinding
	Settings string
	// Nil when this binding was already there: nothing was written.
	AuditEventID uuid.UUID
}

// Writes the row mainnet never writes by itself, and only the one its seed derives: the row is immutable.
func BindTreasury(
	ctx context.Context, db *gorm.DB, request BindTreasuryRequest, derive TreasuryDeriver,
) (BoundTreasury, error) {
	if db == nil || request.BlockchainID == uuid.Nil || derive == nil {
		return BoundTreasury{}, errors.New("bind treasury requires a database, a blockchain id and a seed to derive from")
	}
	operator, reason := strings.TrimSpace(request.Operator), strings.TrimSpace(request.Reason)
	if operator == "" || reason == "" {
		return BoundTreasury{}, errors.New("bind treasury requires an operator and a reason")
	}
	if err := terminalReason(reason); err != nil {
		return BoundTreasury{}, fmt.Errorf("%w; nothing was bound", err)
	}
	if _, err := terminalOperator(operator); err != nil {
		return BoundTreasury{}, fmt.Errorf("%w; nothing was bound", err)
	}
	derived, settings, err := derive(ctx, request.BlockchainID)
	if err != nil {
		return BoundTreasury{}, fmt.Errorf("%w; nothing was bound", err)
	}
	check := provisioning.CheckEVMAddress
	if derived.CoinType == utils.TronCoinType {
		check = provisioning.CheckTronAddress
	}
	if err := check(request.Address); err != nil {
		return BoundTreasury{}, fmt.Errorf("the address you entered, %v: copy it again as both of your tools print "+
			"it; nothing was bound", err)
	}
	if request.Address != derived.MainAddress {
		return BoundTreasury{}, fmt.Errorf("%w: %s derive %q at %s, not the %q you entered. If both of your tools "+
			"print %q, this environment holds another seed or passphrase: correct them in your secret manager and "+
			"recreate the api with up -d --force-recreate api before you bind; never bind an address your tools did "+
			"not derive. "+
			"Nothing was bound", ErrTreasuryNotDerived, settings, derived.MainAddress, derived.MainDerivationPath,
			request.Address, request.Address)
	}

	result := BoundTreasury{Binding: derived, Settings: settings}
	err = db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		found := tx.Raw(`SELECT name || ' (' || network || ')' FROM blockchains WHERE id = ?`, request.BlockchainID).
			Scan(&result.Network)
		if found.Error != nil {
			return fmt.Errorf("read the network: %w", found.Error)
		}
		if found.RowsAffected != 1 {
			return fmt.Errorf("network %s is not in this database yet: start the api once, so that it writes "+
				"the network catalog, then run this again; nothing was bound", request.BlockchainID)
		}
		inserted := tx.Exec(`
			INSERT INTO chain_signer_bindings (
				blockchain_id, signer_profile, derivation_scheme, coin_type,
				main_address, main_derivation_path, activated_at, created_by, change_reason, created_at
			) VALUES (?, ?, ?, ?, ?, ?, CURRENT_TIMESTAMP, ?, ?, CURRENT_TIMESTAMP)
			ON CONFLICT (blockchain_id) DO NOTHING
		`, request.BlockchainID, derived.Profile, derived.DerivationScheme, int64(derived.CoinType),
			derived.MainAddress, derived.MainDerivationPath, operator, reason)
		if inserted.Error != nil {
			return fmt.Errorf("bind the treasury: %w", inserted.Error)
		}
		if inserted.RowsAffected == 0 {
			return alreadyBound(tx, request.BlockchainID, result.Network, derived, check)
		}
		auditID, err := recordAuditTx(tx, auditEntry{
			Operator: operator, Action: "chain_signer_binding.bind",
			TargetType: "blockchain", TargetID: request.BlockchainID.String(),
			After: map[string]any{
				"signer_profile": derived.Profile, "derivation_scheme": derived.DerivationScheme,
				"coin_type": derived.CoinType, "main_address": derived.MainAddress,
				"main_derivation_path": derived.MainDerivationPath,
			},
			Metadata: map[string]any{"reason": reason, "derived_from": settings},
		})
		result.AuditEventID = auditID
		return err
	})
	if err != nil {
		return BoundTreasury{}, err
	}
	return result, nil
}

// The same binding again changes nothing; any other is refused, never replaced.
func alreadyBound(
	tx *gorm.DB, blockchainID uuid.UUID, network string, derived provisioning.SignerBinding, check func(string) error,
) error {
	var stored models.ChainSignerBinding
	if err := tx.First(&stored, "blockchain_id = ?", blockchainID).Error; err != nil {
		return fmt.Errorf("read the stored binding: %w", err)
	}
	if stored.SignerProfile == derived.Profile && stored.DerivationScheme == derived.DerivationScheme &&
		stored.CoinType == int64(derived.CoinType) && stored.MainAddress == derived.MainAddress &&
		stored.MainDerivationPath == derived.MainDerivationPath {
		return nil
	}
	if err := check(stored.MainAddress); err != nil {
		return provisioning.MistypedBinding(blockchainID, err)
	}
	return fmt.Errorf("%s (%s) is already bound to %q at %s under signer profile %q, and the row is immutable: "+
		"recreate the api with the seed and passphrase that derive it; nothing was bound",
		network, blockchainID, stored.MainAddress, stored.MainDerivationPath, stored.SignerProfile)
}

func runBindTreasury(ctx context.Context, db *gorm.DB, output io.Writer, args []string) error {
	set := flag.NewFlagSet("bind-treasury", flag.ContinueOnError)
	set.SetOutput(output)
	chain := set.String("chain", "", "blockchain id")
	address := set.String("address", "", "the treasury address both of your offline tools derived")
	operator := set.String("operator", "", "who is accountable")
	reason := set.String("reason", "", "why this treasury is bound")
	if err := parseFlags(set, args); err != nil {
		return err
	}
	blockchainID, err := uuid.Parse(*chain)
	if err != nil {
		return fmt.Errorf("-chain must be a blockchain uuid: %w", err)
	}
	who, err := terminalOperator(*operator)
	if err != nil {
		return err
	}
	bound, err := BindTreasury(ctx, db, BindTreasuryRequest{
		BlockchainID: blockchainID, Address: *address, Operator: who, Reason: *reason,
	}, Treasuries)
	if err != nil {
		return err
	}
	if bound.AuditEventID == uuid.Nil {
		fmt.Fprintf(output, "the %s treasury was already bound to %s; nothing changed\n",
			bound.Network, bound.Binding.MainAddress)
		return nil
	}
	fmt.Fprintf(output, `bound the %s treasury to %s
  network:      %s
  derived from: %s
  path:         %s
  profile:      %s
  audit event:  %s

The binding is immutable. Recreate the api (up -d --force-recreate api) to compose
the network; left alone, it composes it within five minutes and restarts itself.
`, bound.Network, bound.Binding.MainAddress, blockchainID, bound.Settings, bound.Binding.MainDerivationPath,
		bound.Binding.Profile, bound.AuditEventID)
	return nil
}
