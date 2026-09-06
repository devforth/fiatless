package constants

import (
	"context"
	"encoding/json"
	"errors"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fmt"
	"time"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// InitDatabaseData seeds reference data in dependency order: coins and chains,
// then blockchains and tokens. Every step is an idempotent upsert keyed by
// deterministic UUID.
func InitDatabaseData(ctx context.Context, repos *repositories.Repositories) error {
	if err := initCoins(ctx, repos); err != nil {
		return err
	}
	if err := initChains(ctx, repos); err != nil {
		return err
	}
	if err := initBlockchains(ctx, repos); err != nil {
		return err
	}
	if err := initTokens(ctx, repos); err != nil {
		return err
	}

	return nil
}

// initCoins seeds one logical coin row per Coin in the registry. IDs are derived
// from each coin's immutable Code.
func initCoins(ctx context.Context, repos *repositories.Repositories) error {
	for _, coin := range Coins {
		metadata, err := json.Marshal(map[string]any{"rate_sources": coin.RateSources})
		if err != nil {
			return err
		}
		meta := datatypes.JSON(metadata)
		c := models.Coin{
			ID:          coin.CoinID(),
			Code:        coin.Code,
			Name:        coin.Name,
			Symbol:      coin.Symbol,
			LogoURL:     coin.LogoURL,
			YahooSymbol: coin.YahooSymbol,
			IsActive:    coin.IsActive,
			Meta:        &meta,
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

// initChains seeds one logical chain row per ChainInfo, linking each to its
// native coin. IDs are derived from each chain's Code.
func initChains(ctx context.Context, repos *repositories.Repositories) error {
	for _, chain := range Chains {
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

// initBlockchains seeds one row per concrete network.
func initBlockchains(ctx context.Context, repos *repositories.Repositories) error {
	blockchains := []models.Blockchain{
		{
			ID:          uuid.MustParse(TronMainnetBlockchainID),
			Name:        "Tron",
			Symbol:      "TRX",
			Network:     "MAINNET",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://tronscan.org/#/transaction/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(TronNileBlockchainID),
			Name:        "Tron",
			Symbol:      "TRX",
			Network:     "NILE",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://nile.tronscan.org/#/transaction/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(EthereumSepoliaBlockchainID),
			Name:        "Ethereum",
			Symbol:      "ETH",
			Network:     "SEPOLIA",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://sepolia.etherscan.io/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(EthereumMainnetBlockchainID),
			Name:        "Ethereum",
			Symbol:      "ETH",
			Network:     "MAINNET",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://etherscan.io/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(BSCTestnetBlockchainID),
			Name:        "Binance Smart Chain",
			Symbol:      "BSC",
			Network:     "TESTNET",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://testnet.bscscan.com/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(BSCMainnetBlockchainID),
			Name:        "Binance Smart Chain",
			Symbol:      "BSC",
			Network:     "MAINNET",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://bscscan.com/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(BitcoinMainnetBlockchainID),
			Name:        "Bitcoin",
			Symbol:      "BTC",
			Network:     "MAINNET",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://mempool.space/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(BitcoinSignetBlockchainID),
			Name:        "Bitcoin",
			Symbol:      "BTC",
			Network:     "SIGNET",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://mempool.space/signet/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(SolanaMainnetBlockchainID),
			Name:        "Solana",
			Symbol:      "SOL",
			Network:     "MAINNET",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://solscan.io/tx/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(SolanaDevnetBlockchainID),
			Name:        "Solana",
			Symbol:      "SOL",
			Network:     "DEVNET",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://solscan.io/tx/{{tx_id}}?cluster=devnet",
		},
		{
			ID:          uuid.MustParse(XRPLMainnetBlockchainID),
			Name:        "XRPL",
			Symbol:      "XRP",
			Network:     "MAINNET",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://livenet.xrpl.org/transactions/{{tx_id}}",
		},
		{
			ID:          uuid.MustParse(XRPLTestnetBlockchainID),
			Name:        "XRPL",
			Symbol:      "XRP",
			Network:     "TESTNET",
			LogoURL:     "",
			CreatedAt:   time.Now(),
			UpdatedAt:   time.Now(),
			ExplorerURL: "https://testnet.xrpl.org/transactions/{{tx_id}}",
		},
	}

	for _, blockchain := range blockchains {
		// Link each concrete network to its logical chain.
		chainID, ok := ChainIDForBlockchain(blockchain.ID.String())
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

// initTokens seeds one token row per Coin deployment, with IDs derived from
// blockchain and contract address.
func initTokens(ctx context.Context, repos *repositories.Repositories) error {
	for _, coin := range Coins {
		for _, deployment := range coin.Deployments {
			var contractAddress *string
			if deployment.Address != "" {
				addr := deployment.Address
				contractAddress = &addr
			}

			token := models.Token{
				ID:              deployment.TokenID(),
				CoinID:          coin.CoinID(),
				ContractAddress: contractAddress,
				Name:            coin.Name,
				Symbol:          coin.Symbol,
				Type:            deployment.Type,
				Decimals:        deployment.Decimals,
				BlockchainID:    uuid.MustParse(deployment.BlockchainID),
				LogoURL:         coin.LogoURL,
				YahooSymbol:     coin.YahooSymbol,
				CreatedAt:       time.Now(),
				UpdatedAt:       time.Now(),
			}

			existing, err := repos.Token.GetToken(ctx, &models.Token{ID: token.ID})
			if err != nil && !errors.Is(err, gorm.ErrRecordNotFound) {
				return err
			}
			if existing == nil {
				if err := repos.Token.AddToken(ctx, &token); err != nil {
					return err
				}
			}
		}
	}

	return nil
}
