package repositories_test

import (
	"context"
	"testing"

	"fiatless/internal/constants"
	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
)

// TestEntityReadsPreloadParents verifies that token reads embed their Coin and
// blockchain reads embed their Chain, and — critically — that the JOIN-based
// "active" queries do not let the parent's columns (id/name/symbol, shared
// across both tables) overwrite the child's own identity.
func TestEntityReadsPreloadParents(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	repos := repositories.NewRepositories(db)
	ctx := context.Background()

	if err := constants.InitDatabaseData(ctx, repos); err != nil {
		t.Fatalf("seed reference data: %v", err)
	}

	ethMainnet := uuid.MustParse(constants.EthereumMainnetBlockchainID)

	assertTokens := func(label string, tokens []models.Token) {
		t.Helper()
		if len(tokens) == 0 {
			t.Fatalf("%s: expected tokens, got none", label)
		}
		for _, tk := range tokens {
			if tk.BlockchainID != ethMainnet {
				t.Fatalf("%s: token blockchain_id corrupted: got %s", label, tk.BlockchainID)
			}
			if tk.CoinID == uuid.Nil {
				t.Fatalf("%s: token %s has nil coin_id", label, tk.ID)
			}
			if tk.ID == tk.CoinID {
				t.Fatalf("%s: token id == coin id (%s) — JOIN column collision", label, tk.ID)
			}
			if tk.Coin.ID == uuid.Nil {
				t.Fatalf("%s: Coin not preloaded for token %s", label, tk.ID)
			}
			if tk.Coin.ID != tk.CoinID {
				t.Fatalf("%s: preloaded Coin.ID %s != token.CoinID %s", label, tk.Coin.ID, tk.CoinID)
			}
		}
	}

	plain, err := repos.Token.GetTokens(ctx, &models.Token{BlockchainID: ethMainnet})
	if err != nil {
		t.Fatalf("GetTokens: %v", err)
	}
	assertTokens("GetTokens", plain)

	active, err := repos.Token.GetActiveTokens(ctx, &models.Token{BlockchainID: ethMainnet})
	if err != nil {
		t.Fatalf("GetActiveTokens: %v", err)
	}
	assertTokens("GetActiveTokens", active)

	// Blockchain single read preloads Chain and keeps its own identity.
	bc, err := repos.Blockchain.GetBlockchainByID(ctx, ethMainnet)
	if err != nil {
		t.Fatalf("GetBlockchainByID: %v", err)
	}
	if bc.ID != ethMainnet {
		t.Fatalf("blockchain id corrupted: got %s", bc.ID)
	}
	if bc.Chain.ID == uuid.Nil || bc.Chain.ID != bc.ChainID {
		t.Fatalf("Chain not preloaded correctly: chain.ID=%s chainID=%s", bc.Chain.ID, bc.ChainID)
	}

	// Active blockchains (JOIN chains) must keep blockchain identity + preload Chain.
	activeBcs, err := repos.Blockchain.GetActiveBlockchains(ctx, nil)
	if err != nil {
		t.Fatalf("GetActiveBlockchains: %v", err)
	}
	var found *models.Blockchain
	for _, b := range activeBcs {
		if b.ID == ethMainnet {
			found = b
			break
		}
	}
	if found == nil {
		t.Fatalf("GetActiveBlockchains did not return eth mainnet by its real id (column collision?)")
	}
	if found.Chain.ID == uuid.Nil || found.Chain.ID != found.ChainID {
		t.Fatalf("active blockchain Chain not preloaded: chain.ID=%s chainID=%s", found.Chain.ID, found.ChainID)
	}
}
