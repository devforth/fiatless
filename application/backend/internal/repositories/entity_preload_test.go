package repositories_test

import (
	"context"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/builtins"
	"github.com/devforth/fiatless/application/backend/internal/chainids"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

func TestEntityReadsPreloadParents(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	repos := repositories.NewRepositories(db)
	ctx := context.Background()

	if err := builtins.Seed(ctx, repos); err != nil {
		t.Fatalf("seed reference data: %v", err)
	}
	ethMainnet := uuid.MustParse(chainids.EthereumMainnetBlockchainID)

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
}
