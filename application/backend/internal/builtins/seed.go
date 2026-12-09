package builtins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const seedLock = "fiatless:seed"

// Insert-only: an existing row is never updated from this seed.
func Seed(ctx context.Context, repos *repositories.Repositories) error {
	return repos.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Replicas booting at once on an empty database would each insert the rows the other checked for.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, seedLock).Error; err != nil {
			return err
		}
		repos := repositories.NewRepositories(tx)
		if err := initCoins(ctx, repos); err != nil {
			return err
		}
		if err := initChains(ctx, repos); err != nil {
			return err
		}
		return initBlockchains(ctx, repos)
	})
}

func initCoins(ctx context.Context, repos *repositories.Repositories) error {
	for _, coin := range constants.Coins {
		encoded, err := json.Marshal(coin.RateSources)
		if err != nil {
			return err
		}
		rateSources := datatypes.JSON(encoded)
		c := models.Coin{
			ID:          coin.CoinID(),
			Code:        coin.Code,
			Name:        coin.Name,
			Symbol:      coin.Symbol,
			LogoURL:     coin.LogoURL,
			RateSources: &rateSources,
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
		}

		existing, err := repos.Coin.GetCoin(ctx, &models.Coin{ID: c.ID})
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if existing == nil {
			if err := repos.Coin.AddCoin(ctx, &c); err != nil {
				return err
			}
		}
	}

	return nil
}

func initChains(ctx context.Context, repos *repositories.Repositories) error {
	for _, chain := range constants.Chains {
		nativeCoinID := chain.NativeCoinID()
		c := models.Chain{
			ID:           chain.ChainID(),
			Code:         chain.Code,
			Name:         chain.Name,
			Symbol:       chain.Symbol,
			NativeCoinID: &nativeCoinID,
			LogoURL:      chain.LogoURL,
			IsActive:     true,
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		}

		existing, err := repos.Chain.GetChain(ctx, &models.Chain{ID: c.ID})
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if existing == nil {
			if err := repos.Chain.AddChain(ctx, &c); err != nil {
				return err
			}
		}
	}

	return nil
}

func initBlockchains(ctx context.Context, repos *repositories.Repositories) error {
	blockchains := []models.Blockchain{
		{
			ID:          uuid.MustParse(constants.TronMainnetBlockchainID),
			Name:        "TRON",
			Symbol:      "TRX",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://tronscan.org/#/transaction/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(constants.TronNileBlockchainID),
			Name:        "TRON",
			Symbol:      "TRX",
			Network:     "NILE",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://nile.tronscan.org/#/transaction/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(constants.EthereumSepoliaBlockchainID),
			Name:        "Ethereum",
			Symbol:      "ETH",
			Network:     "SEPOLIA",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://sepolia.etherscan.io/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(constants.EthereumMainnetBlockchainID),
			Name:        "Ethereum",
			Symbol:      "ETH",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://etherscan.io/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(constants.BSCTestnetBlockchainID),
			Name:        "BNB Smart Chain",
			Symbol:      "BSC",
			Network:     "TESTNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://testnet.bscscan.com/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(constants.BSCMainnetBlockchainID),
			Name:        "BNB Smart Chain",
			Symbol:      "BSC",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://bscscan.com/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(constants.BitcoinMainnetBlockchainID),
			Name:        "Bitcoin",
			Symbol:      "BTC",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://mempool.space/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(constants.BitcoinSignetBlockchainID),
			Name:        "Bitcoin",
			Symbol:      "BTC",
			Network:     "SIGNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://mempool.space/signet/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(constants.SolanaMainnetBlockchainID),
			Name:        "Solana",
			Symbol:      "SOL",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://solscan.io/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(constants.SolanaDevnetBlockchainID),
			Name:        "Solana",
			Symbol:      "SOL",
			Network:     "DEVNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://solscan.io/tx/{{tx_id}}?cluster=devnet",
		},
		{
			ID:          uuid.MustParse(constants.XRPLMainnetBlockchainID),
			Name:        "XRPL",
			Symbol:      "XRP",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://livenet.xrpl.org/transactions/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(constants.XRPLTestnetBlockchainID),
			Name:        "XRPL",
			Symbol:      "XRP",
			Network:     "TESTNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://testnet.xrpl.org/transactions/{{tx_id}}",
		},
	}

	for _, blockchain := range blockchains {
		chainID, ok := constants.ChainIDForBlockchain(blockchain.ID.String())
		if !ok {
			return fmt.Errorf("no logical chain mapped for blockchain %s (%s %s)", blockchain.ID, blockchain.Name, blockchain.Network)
		}
		blockchain.ChainID = chainID

		existing, err := repos.Blockchain.GetBlockchainByID(ctx, blockchain.ID)
		if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
			return err
		}
		if existing == nil {
			if err := repos.Blockchain.AddBlockchain(ctx, &blockchain); err != nil {
				return err
			}
		}
	}

	return nil
}
