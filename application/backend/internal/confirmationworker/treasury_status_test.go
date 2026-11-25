package confirmationworker

import (
	"context"
	"errors"
	"testing"

	"fiatless/internal/testutil"

	"github.com/shopspring/decimal"
	"gorm.io/gorm"
)

// One place the console reads, per network and asset: counted since when, or why not.
func TestTreasuryFundingSaysWhyItIsNotCounted(t *testing.T) {
	t.Parallel()
	for _, test := range []struct {
		name    string
		network treasuryNetwork
		binding string
	}{
		{"bitcoin legacy", legacyTreasury, ""},
		{"a signer bound elsewhere", tronTreasury, "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t"},
		{"an EVM signer bound elsewhere", evmTreasury, "0x4444444444444444444444444444444444444444"},
	} {
		t.Run("family off: "+test.name, func(t *testing.T) {
			f := seedTreasuryNetwork(t, test.network)
			if test.binding != "" {
				mustExec(t, f.db, `
					INSERT INTO chain_signer_bindings (
						blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
						main_derivation_path, activated_at, created_by, change_reason
					) VALUES (?, 'local', 'bip44', 195, ?, 'm/44h/195h/0h/0/0', now(), 'test', 'fixture')`,
					f.blockchainID, test.binding)
			}
			f.completeHistory(t, 1, f.assetID)
			f.requireIdle(t)
			f.requireReason(t, f.assetID, "family_off")
		})
	}

	// Its history cannot certify the treasury, so no catch-up opens its gate; the first Count does.
	t.Run("EVM needs a count, whatever the spelling of its binding", func(t *testing.T) {
		f := seedTreasuryNetwork(t, evmTreasury)
		mustExec(t, f.db, `
			INSERT INTO chain_signer_bindings (
				blockchain_id, signer_profile, derivation_scheme, coin_type, main_address,
				main_derivation_path, activated_at, created_by, change_reason
			) VALUES (?, 'local', 'bip44', 60, upper(?), 'm/44h/60h/0h/0/0', now(), 'test', 'fixture')`,
			f.blockchainID, f.network.treasury)
		f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "9"},
		}})
		f.completeHistory(t, 1, f.assetID)
		f.requireIdle(t)
		f.requireReason(t, f.assetID, "needs_count")
		if _, open := f.gate(t, f.assetID); open {
			t.Fatal("an EVM treasury opened its gate without a Count")
		}
	})

	t.Run("history incomplete, catching up, counted", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		token := f.token(t, "tron:trc20:TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", 1)
		f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "9"},
		}})
		held, _ := f.record(t, treasuryTransaction{position: 15, stalled: true, history: true, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "-2"},
		}})
		f.requireReason(t, f.assetID, "history_incomplete")

		f.completeHistory(t, 1, f.assetID)
		f.requireIdle(t)
		f.requireReason(t, f.assetID, "catching_up")
		f.requireReason(t, token, "history_incomplete")

		confirmStalled(t, f, held)
		f.drain(t)
		if status := f.status(t, f.assetID); !status.Counted || status.CountedSince == nil || status.Reason != nil {
			t.Fatalf("status after the catch-up = %+v, want counted", status)
		}
		// A re-walk, even a failed one, leaves an open asset counted.
		f.rewalk(t)
		f.failWalk(t)
		if status := f.status(t, f.assetID); !status.Counted || status.Reason != nil {
			t.Fatalf("status with the walk failed = %+v, want still counted", status)
		}
	})

	t.Run("the console reads it and the gates, and writes neither", func(t *testing.T) {
		f := seedTreasuryNetwork(t, tronTreasury)
		f.completeHistory(t, 1, f.assetID)
		f.drain(t)
		testutil.WithPostgresRole(t, f.db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
			var counted int64
			if err := admin.Raw(`SELECT count(*) FROM treasury_funding_status WHERE blockchain_id = ? AND counted`,
				f.blockchainID).Scan(&counted).Error; err != nil || counted != 1 {
				t.Fatalf("the console read %d counted assets, %v; want the native one", counted, err)
			}
			var gates int64
			if err := admin.Raw(`SELECT count(*) FROM treasury_funding_gates WHERE blockchain_id = ?`,
				f.blockchainID).Scan(&gates).Error; err != nil || gates != 1 {
				t.Fatalf("the console read %d gates, %v; want one", gates, err)
			}
			testutil.RequireRefusal(t, admin.Exec(`
				INSERT INTO treasury_funding_refusals (blockchain_id, chain_asset_id) VALUES (?, ?)`,
				f.blockchainID, f.assetID).Error, "42501", "permission denied", "the console refuses a catch-up")
			testutil.RequireRefusal(t, admin.Exec(`UPDATE treasury_funding_gates SET opened_position = 0`).Error,
				"42501", "permission denied", "the console moves a gate")
		})
	})
}

// The worker runs as fiatless_runtime: the refusal it records and the status it reads need their grants.
func TestTheCatchUpRefusalRunsAsTheRuntimeRole(t *testing.T) {
	f := seedTreasuryNetwork(t, tronTreasury)
	for position := int64(1); position <= 2; position++ {
		f.record(t, treasuryTransaction{position: position, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "1"},
		}})
	}
	f.completeHistory(t, 1, f.assetID)
	limit := treasuryCatchUpLimit
	t.Cleanup(func() { treasuryCatchUpLimit = limit })
	pass := func() {
		t.Helper()
		testutil.WithPostgresRole(t, f.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
			processor, err := NewProcessor(runtime, "treasury-runtime-test")
			if err != nil {
				t.Fatal(err)
			}
			if err := processor.ProcessNext(context.Background(), f.blockchainID, f.stream); err != nil &&
				!errors.Is(err, ErrNoTransaction) {
				t.Fatalf("an idle pass as the runtime role: %v", err)
			}
		})
	}

	treasuryCatchUpLimit = 1
	pass()
	f.requireReason(t, f.assetID, "over_the_cap")
	// Recounted once the refusal is old enough: the upsert takes the runtime's UPDATE grant.
	mustExec(t, f.db, `UPDATE treasury_funding_refusals SET refused_at = refused_at - interval '61 minutes'`)
	pass()
	f.requireReason(t, f.assetID, "over_the_cap")
	var renewed bool
	if err := f.db.Raw(`SELECT refused_at > clock_timestamp() - interval '1 minute' FROM treasury_funding_refusals`).
		Row().Scan(&renewed); err != nil || !renewed {
		t.Fatalf("the recount did not renew the refusal (%t, %v)", renewed, err)
	}

	treasuryCatchUpLimit = 2
	mustExec(t, f.db, `UPDATE treasury_funding_refusals SET refused_at = refused_at - interval '61 minutes'`)
	pass()
	if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("2")) {
		t.Fatalf("balance = %s, want the backlog of 2 posted by the runtime role", got)
	}
}

// An XRPL walk proves [floor, boundary] only. Its gate opens once the node's own balance reading adds up to the
// walked history: money from before the floor is missing from the sum, so such a treasury never opens.
func TestAnXRPLTreasuryWalkedFromAFloorOpensNoGate(t *testing.T) {
	t.Parallel()
	t.Run("funded before the floor", func(t *testing.T) {
		f := seedTreasuryNetwork(t, xrplTreasury)
		// Its 500 XRP arrived before the floor; the walk found only the later 400 it sent.
		spend, _ := f.record(t, treasuryTransaction{position: 30, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "-400"},
			{address: f.network.foreign, amount: "400"},
		}})
		f.completeHistory(t, 1, f.assetID)
		f.readXRPLTreasury(t, 100_000_000, 999)
		f.requireIdle(t)
		if _, opened := f.gate(t, f.assetID); opened {
			t.Fatal("the gate opened on a walk that misses the treasury's funding")
		}
		if got := f.posted(t, spend); len(got) != 0 {
			t.Fatalf("postings = %q, want none: the ledger would read -400 against 100 on chain", got)
		}
		f.requireReason(t, f.assetID, "history_unproven")
	})

	t.Run("walked from its first transaction", func(t *testing.T) {
		f := seedTreasuryNetwork(t, xrplTreasury)
		f.record(t, treasuryTransaction{position: 10, effects: []treasuryEffect{
			{address: f.network.foreign, amount: "-500"},
			{address: f.network.treasury, amount: "500"},
		}})
		f.record(t, treasuryTransaction{position: 30, effects: []treasuryEffect{
			{address: f.network.treasury, amount: "-400"},
			{address: f.network.foreign, amount: "400"},
		}})
		f.completeHistory(t, 1, f.assetID)
		f.requireIdle(t)
		if _, opened := f.gate(t, f.assetID); opened {
			t.Fatal("the gate opened with no reading of the node's balance to prove the walk")
		}
		f.requireReason(t, f.assetID, "history_unproven")

		f.readXRPLTreasury(t, 100_000_000, 999)
		f.drain(t)
		if position, opened := f.gate(t, f.assetID); !opened || position != 30 {
			t.Fatalf("gate = %d/%t, want opened at the backlog's top block 30", position, opened)
		}
		if got := f.balance(t, f.assetID); !got.Equal(decimal.RequireFromString("100")) {
			t.Fatalf("balance = %s, want the 100 the node reads", got)
		}
	})
}
