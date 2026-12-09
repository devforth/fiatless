package builtins

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/constants"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/repositories"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

func TestCoinSeedsProvideRateMetadataWithoutReplacingOperatorSettings(t *testing.T) {
	cleanup, err := testutil.StartSharedPostgres()
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	db := testutil.NewPostgresDB(t)
	repos := repositories.NewRepositories(db)
	ctx := context.Background()
	if err := initCoins(ctx, repos); err != nil {
		t.Fatal(err)
	}
	for _, seed := range constants.Coins {
		coin, err := repos.Coin.GetCoin(ctx, &models.Coin{ID: seed.CoinID()})
		if err != nil || coin.RateSources == nil {
			t.Fatalf("seed %s: %#v, %v", seed.Code, coin, err)
		}
		var sources map[string]string
		if err := json.Unmarshal(*coin.RateSources, &sources); err != nil || len(sources) == 0 {
			t.Fatalf("seed %s has no provider mappings: %v", seed.Code, err)
		}
		for provider, instrument := range seed.RateSources {
			if sources[provider] != instrument {
				t.Fatalf("seed %s lost %s mapping", seed.Code, provider)
			}
		}
	}
	if err := db.Exec(`UPDATE coins SET rate_sources = '{"kraken":"OPERATORUSD"}'::jsonb WHERE code = 'btc'`).Error; err != nil {
		t.Fatal(err)
	}
	if err := initCoins(ctx, repos); err != nil {
		t.Fatal(err)
	}
	var preserved bool
	if err := db.Raw(`SELECT rate_sources = '{"kraken":"OPERATORUSD"}'::jsonb FROM coins WHERE code = 'btc'`).Scan(&preserved).Error; err != nil || !preserved {
		t.Fatalf("reinitialization replaced the operator's price sources: %v", err)
	}
}
