package chains

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/provisioning"
	"github.com/devforth/fiatless/application/backend/internal/dbclock"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/wallet"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

const (
	ethereumEnvSignerProfile = "ethereum-env"
	bscEnvSignerProfile      = "bsc-env"
)

// The custody identity a network's seed derives; the profile is a label, stored and never compared.
type evmSigner struct {
	blockchainID                             uuid.UUID
	profile, mainAddress, mainDerivationPath string
}

// A stored binding this seed does not derive is returned as a *provisioning.TreasuryHalt, and nothing is written.
func admitEVMSigner(ctx context.Context, db *gorm.DB, signer evmSigner) error {
	if db == nil {
		return errors.New("EVM signer admission requires a database")
	}
	if signer.blockchainID == uuid.Nil {
		return errors.New("EVM signer binding requires a blockchain ID")
	}
	return db.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Replicas wait on each other instead of racing the insert.
		if err := tx.Exec("SELECT pg_advisory_xact_lock(hashtextextended(?, 0))",
			"evm-signer:"+signer.blockchainID.String()).Error; err != nil {
			return fmt.Errorf("lock EVM signer binding for %s: %w", signer.blockchainID, err)
		}
		databaseNow, err := dbclock.Transaction(tx)
		if err != nil {
			return fmt.Errorf("read database time for EVM signer admission: %w", err)
		}
		var binding models.ChainSignerBinding
		err = tx.First(&binding, "blockchain_id = ?", signer.blockchainID).Error
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return fmt.Errorf("load EVM signer binding for %s: %w", signer.blockchainID, err)
		}
		bound := err == nil
		if bound {
			if drift := evmSignerDrift(binding, signer); len(drift) > 0 {
				reason := fmt.Errorf("%w: EVM blockchain %s signer binding differs from configured custody "+
					"identity (%s): the stored binding is where this network's funds are and is never edited, so "+
					"recreate the api with the seed and passphrase that derive it; see "+
					"https://fiatless.devforth.io/operate/install/launch-checklist#bind-treasuries",
					provisioning.ErrSignerBindingMismatch, signer.blockchainID, strings.Join(drift, "; "))
				if err := provisioning.CheckEVMAddress(binding.MainAddress); err != nil {
					reason = provisioning.MistypedBinding(signer.blockchainID, err)
				}
				return &provisioning.TreasuryHalt{BlockchainID: signer.blockchainID,
					Bound: binding.MainAddress, Derived: signer.mainAddress, Reason: reason,
					Configured: provisioning.SignerBinding{Profile: signer.profile, DerivationScheme: "bip44",
						CoinType: wallet.EthereumCoinType, MainAddress: signer.mainAddress,
						MainDerivationPath: signer.mainDerivationPath}}
			}
		}
		// After the binding, which names each field that differs.
		if err := validateWalletNamespace(tx, signer); err != nil || bound {
			return err
		}
		binding = models.ChainSignerBinding{
			BlockchainID:     signer.blockchainID,
			SignerProfile:    signer.profile,
			DerivationScheme: "bip44", CoinType: int64(wallet.EthereumCoinType),
			MainAddress: signer.mainAddress, MainDerivationPath: signer.mainDerivationPath,
			ActivatedAt: databaseNow, CreatedBy: "application:first-start",
			ChangeReason: "initial EVM custody binding", CreatedAt: databaseNow,
		}
		if err := tx.Create(&binding).Error; err != nil {
			return fmt.Errorf("create EVM signer binding for %s: %w", signer.blockchainID, err)
		}
		return nil
	})
}

// Each field that differs, stored against what this process derives; all public, as Tron names them.
func evmSignerDrift(stored models.ChainSignerBinding, signer evmSigner) []string {
	var drift []string
	if stored.DerivationScheme != "bip44" {
		drift = append(drift, fmt.Sprintf("scheme %q != configured %q", stored.DerivationScheme, "bip44"))
	}
	if stored.CoinType != int64(wallet.EthereumCoinType) {
		drift = append(drift, fmt.Sprintf("coin type %d != configured %d", stored.CoinType, wallet.EthereumCoinType))
	}
	if stored.MainAddress != signer.mainAddress {
		drift = append(drift, fmt.Sprintf("main address %q != derived %q", stored.MainAddress, signer.mainAddress))
	}
	if stored.MainDerivationPath != signer.mainDerivationPath {
		drift = append(drift, fmt.Sprintf("derivation path %q != derived %q",
			stored.MainDerivationPath, signer.mainDerivationPath))
	}
	return drift
}

func validateWalletNamespace(tx *gorm.DB, signer evmSigner) error {
	var main []struct {
		Address        string `gorm:"column:address"`
		DerivationPath string `gorm:"column:derivation_path"`
	}
	if err := tx.Raw(`
		SELECT main.address, main.derivation_path
		  FROM wallet_meta AS root JOIN wallets AS main ON main.meta_id = root.id AND main.derivation_index = 0
		 WHERE root.blockchain_id = ?`, signer.blockchainID).Scan(&main).Error; err != nil {
		return fmt.Errorf("inspect EVM wallet namespace for %s: %w", signer.blockchainID, err)
	}
	if len(main) == 0 {
		return nil
	}
	if main[0].Address != signer.mainAddress {
		return fmt.Errorf("EVM blockchain %s has a conflicting wallet custody namespace: its wallets were derived "+
			"under main address %q, and the configured seed derives %q; recreate the api with the seed and passphrase "+
			"that derive the stored one; see https://fiatless.devforth.io/operate/install/launch-checklist#bind-treasuries",
			signer.blockchainID, main[0].Address, signer.mainAddress)
	}
	if main[0].DerivationPath != signer.mainDerivationPath {
		return fmt.Errorf("EVM blockchain %s has a conflicting index-0 wallet", signer.blockchainID)
	}
	return nil
}

// Records the halt an admission returned; the network keeps its scanner while its manager stays uninitialized.
func (c *evmChain) halted(chainID int64, err error, from string) bool {
	var halt *provisioning.TreasuryHalt
	if !errors.As(err, &halt) {
		return false
	}
	halt.Network = fmt.Sprintf("eip155:%d", chainID)
	halt.Reason = fmt.Errorf("%s: %w", from, halt.Reason)
	logHalt(halt)
	if c.halts == nil {
		c.halts = make(map[uuid.UUID]provisioning.TreasuryHalt)
	}
	c.halts[halt.BlockchainID] = *halt
	return true
}

func (c *evmChain) TreasuryHalts() []provisioning.TreasuryHalt {
	halts := make([]provisioning.TreasuryHalt, 0, len(c.halts))
	for _, halt := range c.halts {
		halts = append(halts, halt)
	}
	sort.Slice(halts, func(i, j int) bool { return halts[i].Network < halts[j].Network })
	return halts
}
