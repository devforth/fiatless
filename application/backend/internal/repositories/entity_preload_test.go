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

// Also pins that JOIN-based active reads keep the child's id/name/symbol, not the parent's.
func TestEntityReadsPreloadParents(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	repos := repositories.NewRepositories(db)
	ctx := context.Background()

	if err := constants.InitDatabaseData(ctx, repos); err != nil {
		t.Fatalf("seed reference data: %v", err)
	}
	// Coins, chains and networks only: a token is listed by admission, into chain_assets.
	var tokens int64
	if err := db.Table("tokens").Count(&tokens).Error; err != nil {
		t.Fatal(err)
	}
	if tokens != 0 {
		t.Fatalf("the seed wrote %d tokens rows", tokens)
	}

	ethMainnet := uuid.MustParse(constants.EthereumMainnetBlockchainID)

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
