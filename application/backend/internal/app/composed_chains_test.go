package app

import (
	"context"
	"maps"
	"testing"

	"fiatless/internal/config"
)

func TestOnlyComposedChainsAreActive(t *testing.T) {
	// composeEnvironment configures Bitcoin and nothing else.
	composeEnvironment(t, bitcoinGenesisNode(t, signetGenesis))
	assertActiveChains(t, composeApp(t), map[string]bool{
		"bitcoin": true,
		"bsc":     false, "ethereum": false, "solana": false, "tron": false, "xrpl": false,
	})

	// Redeployed with nothing configured: the previous boot's answer is overwritten.
	t.Setenv("BITCOIN_WALLET_MNEMONIC", "")
	assertActiveChains(t, composeApp(t), map[string]bool{
		"bitcoin": false,
		"bsc":     false, "ethereum": false, "solana": false, "tron": false, "xrpl": false,
	})
}

func composeApp(t *testing.T) *App {
	t.Helper()
	cfg, err := config.LoadConfig()
	if err != nil {
		t.Fatalf("load the configuration: %v", err)
	}
	application, err := New(context.Background(), cfg)
	if err != nil {
		t.Fatalf("app.New: %v", err)
	}
	t.Cleanup(func() { _ = application.Scheduler.Shutdown() })
	return application
}

func assertActiveChains(t *testing.T, application *App, want map[string]bool) {
	t.Helper()
	var rows []struct {
		Code     string
		IsActive bool
	}
	if err := application.Repositories.DB.
		Raw("SELECT code, is_active FROM chains").Scan(&rows).Error; err != nil {
		t.Fatalf("read chains: %v", err)
	}
	got := make(map[string]bool, len(rows))
	for _, row := range rows {
		got[row.Code] = row.IsActive
	}
	if !maps.Equal(got, want) {
		t.Fatalf("chains.is_active = %v, want %v", got, want)
	}
}
