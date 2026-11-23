package config

import (
	"context"
	"os"
	"testing"
)

// Unset or empty, a sweep lane runs wherever it may: EVM and Tron in both modes; Bitcoin, Solana and XRPL, refused on mainnet
// until their re-acceptance, on testnet only. A set value always wins, and no other setting moves.
func TestAnUnsetSweepLaneIsOnWhereverItMayRun(t *testing.T) {
	type lanes struct {
		EVM      bool `env:"EVM_SWEEP_ENABLED, default=false"`
		Tron     bool `env:"TRON_SWEEP_ENABLED, default=false"`
		Bitcoin  bool `env:"BITCOIN_SWEEP_ENABLED, default=false"`
		Solana   bool `env:"SOLANA_SWEEP_ENABLED, default=false"`
		XRPL     bool `env:"XRPL_SWEEP_ENABLED, default=false"`
		Outbound bool `env:"EVM_OUTBOUND_ENABLED, default=false"`
	}
	for _, key := range []string{"EVM_SWEEP_ENABLED", "TRON_SWEEP_ENABLED", "BITCOIN_SWEEP_ENABLED",
		"SOLANA_SWEEP_ENABLED", "XRPL_SWEEP_ENABLED", "EVM_OUTBOUND_ENABLED", "MODE"} {
		t.Setenv(key, "")
		if err := os.Unsetenv(key); err != nil {
			t.Fatal(err)
		}
	}
	read := func() lanes {
		t.Helper()
		var got lanes
		if err := ReadSettings(context.Background(), &got); err != nil {
			t.Fatal(err)
		}
		return got
	}

	if got := read(); got != (lanes{EVM: true, Tron: true, Bitcoin: true, Solana: true, XRPL: true}) {
		t.Fatalf("testnet by default reads %+v, want every sweep lane on and nothing else", got)
	}
	t.Setenv("MODE", "testnet")
	if got := read(); got != (lanes{EVM: true, Tron: true, Bitcoin: true, Solana: true, XRPL: true}) {
		t.Fatalf("testnet reads %+v", got)
	}
	t.Setenv("MODE", "mainnet")
	if got := read(); got != (lanes{EVM: true, Tron: true}) {
		t.Fatalf("mainnet reads %+v, want EVM and Tron alone", got)
	}
	t.Setenv("EVM_SWEEP_ENABLED", "false")
	t.Setenv("BITCOIN_SWEEP_ENABLED", "true")
	if got := read(); got != (lanes{Tron: true, Bitcoin: true}) {
		t.Fatalf("mainnet with two set reads %+v, want the set values to win", got)
	}

	// production.env.reference leaves them empty: empty reads as unset, and stays off where mainnet refuses the lane.
	for _, key := range []string{"EVM_SWEEP_ENABLED", "BITCOIN_SWEEP_ENABLED", "SOLANA_SWEEP_ENABLED"} {
		t.Setenv(key, "")
	}
	if got := read(); got != (lanes{EVM: true, Tron: true}) {
		t.Fatalf("mainnet with empty settings reads %+v, want EVM and Tron alone", got)
	}
	t.Setenv("MODE", "testnet")
	if got := read(); got != (lanes{EVM: true, Tron: true, Bitcoin: true, Solana: true, XRPL: true}) {
		t.Fatalf("testnet with empty settings reads %+v, want every sweep lane on", got)
	}
}
