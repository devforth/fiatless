package constants

import (
	"context"
	"encoding/json"
	"testing"

	"fiatless/internal/models"
	"fiatless/internal/repositories"
	"fiatless/internal/testutil"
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
	for _, seed := range Coins {
		coin, err := repos.Coin.GetCoin(ctx, &models.Coin{ID: seed.CoinID()})
		if err != nil || coin.Meta == nil {
			t.Fatalf("seed %s: %#v, %v", seed.Code, coin, err)
		}
		var meta struct {
			RateSources map[string]string `json:"rate_sources"`
		}
		if err := json.Unmarshal(*coin.Meta, &meta); err != nil || len(meta.RateSources) == 0 {
			t.Fatalf("seed %s has no provider mappings: %v", seed.Code, err)
		}
		for provider, instrument := range seed.RateSources {
			if meta.RateSources[provider] != instrument {
				t.Fatalf("seed %s lost %s mapping", seed.Code, provider)
			}
		}
	}
	if err := db.Exec(`UPDATE coins SET meta = '{"rate_sources":{},"operator":"retained"}'::jsonb WHERE code = 'btc'`).Error; err != nil {
		t.Fatal(err)
	}
	if err := initCoins(ctx, repos); err != nil {
		t.Fatal(err)
	}
	var preserved bool
	if err := db.Raw(`SELECT meta = '{"rate_sources":{},"operator":"retained"}'::jsonb FROM coins WHERE code = 'btc'`).Scan(&preserved).Error; err != nil || !preserved {
		t.Fatalf("reinitialization replaced operator metadata: %v", err)
	}
}
