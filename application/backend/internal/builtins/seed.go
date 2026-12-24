package builtins

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

const seedLock = "fiatless:seed"

// Insert-only: an existing row is never updated from this seed.
func Seed(ctx context.Context, repos *repositories.Repositories) error {
	return seeding(ctx, repos, func(repos *repositories.Repositories) error {
		if err := initCoins(ctx, repos); err != nil {
			return err
		}
		if err := initChains(ctx, repos); err != nil {
			return err
		}
		return initBlockchains(ctx, repos)
	})
}

// The coin, chain and network of an EVM network the environment adds, code evm-<chain id>: insert-only too, and its
// environment is what the API tells a testnet by.
func SeedEVMNetwork(ctx context.Context, repos *repositories.Repositories, code, name, symbol, environment string) error {
	nativeCoinID := chainids.DeriveCoinID(code + "-native")
	meta := datatypes.JSON(fmt.Sprintf(`{"environment": %q}`, environment))
	return seeding(ctx, repos, func(repos *repositories.Repositories) error {
		if err := addCoin(ctx, repos, models.Coin{
			ID: nativeCoinID, Code: code + "-native", Name: name, Symbol: symbol,
		}); err != nil {
			return err
		}
		if err := addChain(ctx, repos, models.Chain{
			ID: chainids.DeriveChainID(code), Code: code, Name: name, Symbol: symbol,
			NativeCoinID: &nativeCoinID, IsActive: true,
		}); err != nil {
			return err
		}
		return addBlockchain(ctx, repos, models.Blockchain{
			ID: chainids.DeriveBlockchainID(code), ChainID: chainids.DeriveChainID(code), Name: name, Symbol: symbol,
			Network: "EVM", Meta: &meta,
		})
	})
}

func seeding(ctx context.Context, repos *repositories.Repositories, write func(*repositories.Repositories) error) error {
	return repos.DB.WithContext(ctx).Transaction(func(tx *gorm.DB) error {
		// Replicas booting at once on an empty database would each insert the rows the other checked for.
		if err := tx.Exec(`SELECT pg_advisory_xact_lock(hashtextextended(?, 0))`, seedLock).Error; err != nil {
			return err
		}
		return write(repositories.NewRepositories(tx))
	})
}

func addCoin(ctx context.Context, repos *repositories.Repositories, coin models.Coin) error {
	_, err := repos.Coin.GetCoin(ctx, &models.Coin{ID: coin.ID})
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return repos.Coin.AddCoin(ctx, &coin)
}

func addChain(ctx context.Context, repos *repositories.Repositories, chain models.Chain) error {
	_, err := repos.Chain.GetChain(ctx, &models.Chain{ID: chain.ID})
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return repos.Chain.AddChain(ctx, &chain)
}

func addBlockchain(ctx context.Context, repos *repositories.Repositories, blockchain models.Blockchain) error {
	_, err := repos.Blockchain.GetBlockchainByID(ctx, blockchain.ID)
	if !errors.Is(err, gorm.ErrRecordNotFound) {
		return err
	}
	return repos.Blockchain.AddBlockchain(ctx, &blockchain)
}

func initCoins(ctx context.Context, repos *repositories.Repositories) error {
	for _, coin := range Coins {
		encoded, err := json.Marshal(coin.RateSources)
		if err != nil {
			return err
		}
		rateSources := datatypes.JSON(encoded)
		if err := addCoin(ctx, repos, models.Coin{
			ID:          coin.CoinID(),
			Code:        coin.Code,
			Name:        coin.Name,
			Symbol:      coin.Symbol,
			LogoURL:     coin.LogoURL,
			RateSources: &rateSources,
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
		}); err != nil {
			return err
		}
	}

	return nil
}

func initChains(ctx context.Context, repos *repositories.Repositories) error {
	for _, chain := range Chains {
		nativeCoinID := chain.NativeCoinID()
		if err := addChain(ctx, repos, models.Chain{
			ID:           chain.ChainID(),
			Code:         chain.Code,
			Name:         chain.Name,
			Symbol:       chain.Symbol,
			NativeCoinID: &nativeCoinID,
			LogoURL:      chain.LogoURL,
			IsActive:     true,
			CreatedAt:    time.Now(),
			UpdatedAt:    time.Now(),
		}); err != nil {
			return err
		}
	}

	return nil
}

func initBlockchains(ctx context.Context, repos *repositories.Repositories) error {
	blockchains := []models.Blockchain{
		{
			ID:          uuid.MustParse(chainids.TronMainnetBlockchainID),
			Name:        "TRON",
			Symbol:      "TRX",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://tronscan.org/#/transaction/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(chainids.TronNileBlockchainID),
			Name:        "TRON",
			Symbol:      "TRX",
			Network:     "NILE",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://nile.tronscan.org/#/transaction/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(chainids.EthereumSepoliaBlockchainID),
			Name:        "Ethereum",
			Symbol:      "ETH",
			Network:     "SEPOLIA",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://sepolia.etherscan.io/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(chainids.EthereumMainnetBlockchainID),
			Name:        "Ethereum",
			Symbol:      "ETH",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://etherscan.io/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(chainids.BSCTestnetBlockchainID),
			Name:        "BNB Smart Chain",
			Symbol:      "BSC",
			Network:     "TESTNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://testnet.bscscan.com/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(chainids.BSCMainnetBlockchainID),
			Name:        "BNB Smart Chain",
			Symbol:      "BSC",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://bscscan.com/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(chainids.BitcoinMainnetBlockchainID),
			Name:        "Bitcoin",
			Symbol:      "BTC",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://mempool.space/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(chainids.BitcoinSignetBlockchainID),
			Name:        "Bitcoin",
			Symbol:      "BTC",
			Network:     "SIGNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://mempool.space/signet/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(chainids.SolanaMainnetBlockchainID),
			Name:        "Solana",
			Symbol:      "SOL",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://solscan.io/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(chainids.SolanaDevnetBlockchainID),
			Name:        "Solana",
			Symbol:      "SOL",
			Network:     "DEVNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://solscan.io/tx/{{tx_id}}?cluster=devnet",
		},
		{
			ID:          uuid.MustParse(chainids.XRPLMainnetBlockchainID),
			Name:        "XRPL",
			Symbol:      "XRP",
			Network:     "MAINNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://livenet.xrpl.org/transactions/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(chainids.XRPLTestnetBlockchainID),
			Name:        "XRPL",
			Symbol:      "XRP",
			Network:     "TESTNET",
			CreatedAt:   time.Now(),
			ExplorerURL: "https://testnet.xrpl.org/transactions/{{tx_id}}",
		},
	}

	for _, blockchain := range blockchains {
		chainID, ok := ChainIDForBlockchain(blockchain.ID.String())
		if !ok {
			return fmt.Errorf("no logical chain mapped for blockchain %s (%s %s)", blockchain.ID, blockchain.Name, blockchain.Network)
		}
		blockchain.ChainID = chainID

		if err := addBlockchain(ctx, repos, blockchain); err != nil {
			return err
		}
	}

	return nil
}
