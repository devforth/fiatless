package walletmgr

import (
	"context"
	"errors"
	"fmt"

	"fiatless/internal/models"
	"fiatless/internal/repositories"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

var ErrCustodyRootChanged = errors.New("wallet manager refuses to start")

func EnsureInit(ctx context.Context, repositories *repositories.Repositories, blockchainId uuid.UUID, mainWalletAddress string, mainWalletDerivationPath string) (uuid.UUID, error) {
	walletMeta, err := repositories.WalletMeta.GetWalletMetaByBlockchainIDAndWalletAddress(ctx, blockchainId, mainWalletAddress)
	if err != nil {
		if errors.Is(err, gorm.ErrRecordNotFound) {
			// Keyed by address, so a rotated mnemonic misses this lookup; a second root would restart indexing
			// at 0 and strand every issued address. The database refuses it too.
			if existing, lookupErr := repositories.WalletMeta.GetWalletMetaByBlockchainID(ctx, blockchainId); lookupErr == nil {
				if existing != nil && existing.MainWallet != mainWalletAddress {
					return uuid.Nil, fmt.Errorf(
						"%w: chain %s already has custody root %s but this configuration derives %s; "+
							"a rotated seed would restart address indexing at 0 and orphan every address already issued",
						ErrCustodyRootChanged, blockchainId, existing.MainWallet, mainWalletAddress)
				}
			} else if !errors.Is(lookupErr, gorm.ErrRecordNotFound) {
				return uuid.Nil, lookupErr
			}
			candidate := &models.WalletMeta{
				ID:           uuid.NewSHA1(blockchainId, []byte(mainWalletAddress)),
				MainWallet:   mainWalletAddress,
				BlockchainID: blockchainId,
			}
			if err = repositories.WalletMeta.CreateWalletMeta(ctx, candidate); err == nil {
				walletMeta = candidate
			} else if winner, recoveryErr := repositories.WalletMeta.GetWalletMetaByBlockchainIDAndWalletAddress(ctx, blockchainId, mainWalletAddress); recoveryErr == nil {
				walletMeta = winner
			} else {
				return uuid.Nil, err
			}
		} else {
			return uuid.Nil, err
		}
	}

	if err := ensureMainWallet(ctx, repositories, walletMeta.ID, mainWalletAddress, mainWalletDerivationPath); err != nil {
		return uuid.Nil, err
	}

	return walletMeta.ID, nil
}

func ensureMainWallet(ctx context.Context, repositories *repositories.Repositories, metaID uuid.UUID, address, derivationPath string) error {
	existing, err := repositories.Wallet.GetWalletByMetadataIDAndAddress(ctx, metaID, address)
	if err == nil {
		return validateMainWallet(existing, metaID, address, derivationPath)
	}
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}

	candidate := &models.Wallet{
		ID:             uuid.NewSHA1(metaID, []byte("main-wallet")),
		Address:        address,
		Index:          0,
		DerivationPath: derivationPath,
		MetaID:         metaID,
	}
	if err := repositories.Wallet.CreateWallet(ctx, candidate); err == nil {
		return nil
	} else if winner, recoveryErr := repositories.Wallet.GetWalletByMetadataIDAndAddress(ctx, metaID, address); recoveryErr == nil {
		return validateMainWallet(winner, metaID, address, derivationPath)
	} else {
		return err
	}
}

func validateMainWallet(wallet *models.Wallet, metaID uuid.UUID, address, derivationPath string) error {
	if wallet == nil || wallet.MetaID != metaID || wallet.Index != 0 ||
		wallet.Address != address || wallet.DerivationPath != derivationPath {
		return fmt.Errorf("wallet manager main-wallet record does not match configured derivation")
	}
	return nil
}

// Atomic; the wallet meta row must already exist.
func IncrementLastAddressIndex(ctx context.Context, repositories *repositories.Repositories, blockchainId uuid.UUID, mainWalletAddress string) (uint32, error) {
	return repositories.WalletMeta.IncrementLastIndex(ctx, blockchainId, mainWalletAddress)
}
