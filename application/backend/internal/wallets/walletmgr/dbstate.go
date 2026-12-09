package walletmgr

import (
	"context"
	"errors"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
)

var ErrCustodyRootChanged = errors.New("wallet manager refuses to start")

// One custody root per chain, written with its main wallet by the first start and read by every later one. A seed that
// derives another main wallet is refused: it would restart address indexing at 0.
func EnsureInit(ctx context.Context, repos *repositories.Repositories, blockchainID uuid.UUID, mainWalletAddress string, mainWalletDerivationPath string) (uuid.UUID, error) {
	db, rootID := repos.DB.WithContext(ctx), uuid.NewSHA1(blockchainID, []byte(mainWalletAddress))
	// A replica that loses the race waits for the winner's commit, writes nothing and reads the winner's below.
	if err := db.Exec(`
		WITH created AS (
		    INSERT INTO wallet_meta (id, blockchain_id) VALUES (?, ?) ON CONFLICT DO NOTHING RETURNING id
		)
		INSERT INTO wallets (id, address, meta_id, derivation_index, derivation_path)
		SELECT ?, ?, root.id, 0, ?
		  FROM (SELECT id FROM created UNION ALL SELECT id FROM wallet_meta WHERE blockchain_id = ?) AS root
		ON CONFLICT (meta_id, derivation_index) DO NOTHING`,
		rootID, blockchainID, uuid.NewSHA1(rootID, []byte("main-wallet")), mainWalletAddress, mainWalletDerivationPath,
		blockchainID).Error; err != nil {
		return uuid.Nil, fmt.Errorf("write the custody root of chain %s: %w", blockchainID, err)
	}
	var main models.Wallet
	if err := db.Where(`derivation_index = 0 AND meta_id = (SELECT id FROM wallet_meta WHERE blockchain_id = ?)`, blockchainID).
		Take(&main).Error; err != nil {
		return uuid.Nil, fmt.Errorf("read the custody root of chain %s: %w", blockchainID, err)
	}
	if main.Address != mainWalletAddress {
		return uuid.Nil, fmt.Errorf(
			"%w: chain %s already has custody root %s but this configuration derives %s; "+
				"a rotated seed would restart address indexing at 0 and orphan every address already issued",
			ErrCustodyRootChanged, blockchainID, main.Address, mainWalletAddress)
	}
	if main.DerivationPath != mainWalletDerivationPath {
		return uuid.Nil, fmt.Errorf("wallet manager main-wallet record does not match configured derivation")
	}
	return main.MetaID, nil
}
