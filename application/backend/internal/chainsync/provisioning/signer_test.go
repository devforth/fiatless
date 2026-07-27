package provisioning_test

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

// networkFixture is the minimum a network needs to exist before provisioning:
// a coin, a chain that names it native, and a blockchain.
func networkFixture(t *testing.T) (*gorm.DB, uuid.UUID) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]
	for _, statement := range []struct {
		query string
		args  []any
	}{
		{`INSERT INTO coins (id, code, name, symbol, is_active)
		  VALUES (?, ?, 'Tron', 'TRX', true)`, []any{coinID, "trx-" + suffix}},
		{`INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		  VALUES (?, ?, 'Tron', 'TRX', ?, true)`, []any{chainID, "tron-" + suffix, coinID}},
		{`INSERT INTO blockchains (id, chain_id, name, symbol, network)
		  VALUES (?, ?, 'signer test', 'TRX', 'testnet')`, []any{blockchainID, chainID}},
	} {
		if err := db.Exec(statement.query, statement.args...).Error; err != nil {
			t.Fatalf("seed the network fixture: %v", err)
		}
	}
	return db, blockchainID
}

func networkWith(
	blockchainID uuid.UUID, signer *provisioning.SignerBinding, sweep bool,
) provisioning.Network {
	return provisioning.Network{
		BlockchainID: blockchainID, Namespace: "tron", Reference: "0x2b6653dc",
		NativeDecimals: 6, RequiredConfirmations: 19,
		ProvisioningReason: "signer test", VerificationSource: "test",
		Signer: signer, SweepEnabled: sweep,
	}
}

func testnetBinding() *provisioning.SignerBinding {
	return &provisioning.SignerBinding{
		Profile: "local", DerivationScheme: "bip44", CoinType: 195,
		MainAddress:        "TQ5NMqJjW8kFyvLRcXqPn6nMPqrNvVQxQd",
		MainDerivationPath: "m/44'/195'/0'/0/0",
		Mainnet:            false, ChangeReason: "initial Tron custody binding",
	}
}

// TestATestnetBindingIsActivated is the gap this closes. Before it, nothing in
// production wrote chain_signer_bindings for Tron, Bitcoin, Solana or XRPL —
// and that table is an INNER JOIN in withdrawal admission, so every withdrawal
// on those chains failed as "not admitted", the same error an allowlist miss
// produces.
func TestATestnetBindingIsActivated(t *testing.T) {
	db, blockchainID := networkFixture(t)
	if err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, testnetBinding(), false)},
		"test-owner"); err != nil {
		t.Fatalf("seed: %v", err)
	}

	var binding models.ChainSignerBinding
	if err := db.First(&binding, "blockchain_id = ?", blockchainID).Error; err != nil {
		t.Fatalf("no signer binding was written: %v", err)
	}
	if binding.MainAddress != "TQ5NMqJjW8kFyvLRcXqPn6nMPqrNvVQxQd" {
		t.Fatalf("bound address = %q", binding.MainAddress)
	}
	if binding.CoinType != 195 || binding.DerivationScheme != "bip44" {
		t.Fatalf("bound coin type %d scheme %q", binding.CoinType, binding.DerivationScheme)
	}
	// The schema requires activated_at >= created_at. Both come from the
	// DATABASE clock; an app clock a second behind writes a row the CHECK
	// refuses, intermittently and only under skew.
	if binding.ActivatedAt.Before(binding.CreatedAt) {
		t.Fatalf("activated_at %s precedes created_at %s",
			binding.ActivatedAt, binding.CreatedAt)
	}

	// Idempotent: provisioning runs on every startup.
	if err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, testnetBinding(), false)},
		"test-owner"); err != nil {
		t.Fatalf("re-seed with an identical binding: %v", err)
	}
}

// TestMainnetRefusesToInventABinding. chain_signer_bindings is immutable by
// trigger and keyed on blockchain_id, so writing it is a one-way door: a wrong
// address permanently binds the network to funds this deployment may not
// control, and the only recovery is a new blockchain UUID. Production custody
// is a reviewed act, never something a process does because it booted.
func TestMainnetRefusesToInventABinding(t *testing.T) {
	db, blockchainID := networkFixture(t)
	binding := testnetBinding()
	binding.Mainnet = true

	err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, binding, false)}, "test-owner")
	if !errors.Is(err, provisioning.ErrSignerBindingRequired) {
		t.Fatalf("got %v, want ErrSignerBindingRequired", err)
	}
	var count int64
	db.Model(&models.ChainSignerBinding{}).Where("blockchain_id = ?", blockchainID).Count(&count)
	if count != 0 {
		t.Fatal("mainnet provisioning wrote a binding it should have refused")
	}
}

// TestAChangedCustodyIdentityIsRefused is the alarm that matters most.
//
// The usual cause is a changed wallet mnemonic. The stored address is where the
// funds actually ARE; a process configured with different key material would
// issue deposit addresses nobody holds keys for. Every field is compared, not
// just the address: a move to a different custody system would derive the same
// address only by coincidence.
func TestAChangedCustodyIdentityIsRefused(t *testing.T) {
	db, blockchainID := networkFixture(t)
	if err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, testnetBinding(), false)},
		"test-owner"); err != nil {
		t.Fatalf("seed the original binding: %v", err)
	}

	for name, mutate := range map[string]func(*provisioning.SignerBinding){
		"different address": func(b *provisioning.SignerBinding) {
			b.MainAddress = "TWd4WrZ9wn84f5x1hZhL4DHvk738ns5jwb"
		},
		"different path": func(b *provisioning.SignerBinding) {
			b.MainDerivationPath = "m/44'/195'/0'/0/1"
		},
		"different custody system": func(b *provisioning.SignerBinding) {
			b.Profile = "kms"
		},
		"different scheme": func(b *provisioning.SignerBinding) {
			b.DerivationScheme = "bip84"
		},
		"different coin type": func(b *provisioning.SignerBinding) { b.CoinType = 60 },
	} {
		drifted := testnetBinding()
		mutate(drifted)
		err := provisioning.Seed(context.Background(), db,
			[]provisioning.Network{networkWith(blockchainID, drifted, false)}, "test-owner")
		if !errors.Is(err, provisioning.ErrSignerBindingMismatch) {
			t.Fatalf("%s: got %v, want ErrSignerBindingMismatch", name, err)
		}
	}

	// And the original binding is untouched — the row is the record of where
	// funds are and must never be rewritten.
	var binding models.ChainSignerBinding
	if err := db.First(&binding, "blockchain_id = ?", blockchainID).Error; err != nil {
		t.Fatalf("load the binding: %v", err)
	}
	if binding.MainAddress != "TQ5NMqJjW8kFyvLRcXqPn6nMPqrNvVQxQd" {
		t.Fatalf("the stored binding was overwritten: %q", binding.MainAddress)
	}
}

// TestANetworkWithoutASignerIsDepositOnly. EVM provisions its own binding
// through the dynamic-network path, and a deposit-only network needs none, so a
// nil Signer must stay valid rather than becoming a required field.
func TestANetworkWithoutASignerIsDepositOnly(t *testing.T) {
	db, blockchainID := networkFixture(t)
	if err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, nil, false)}, "test-owner"); err != nil {
		t.Fatalf("seed without a signer: %v", err)
	}
	var count int64
	db.Model(&models.ChainSignerBinding{}).Where("blockchain_id = ?", blockchainID).Count(&count)
	if count != 0 {
		t.Fatal("a network with no configured signer got a binding anyway")
	}
}

// TestSweepEnabledIsProvisionedAndReconciled.
//
// chain_asset_states.sweep_enabled defaults to false and every sweep claim query
// requires it, and it has no other writer — no admin surface, no API. Before
// this, the entire EVM/Tron consolidation engine could never select a row: a
// lane that ran its full schedule and consolidated nothing, forever, which is
// indistinguishable from a lane with nothing to do.
//
// The reconcile half matters as much as the create half. Provisioning uses
// check-then-insert, so an existing row is left alone — a deployment that turned
// sweeping on after its first boot would have kept sweep_enabled = false.
func TestSweepEnabledIsProvisionedAndReconciled(t *testing.T) {
	db, blockchainID := networkFixture(t)
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")

	// First boot with sweeping off.
	if err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, nil, false)}, "test-owner"); err != nil {
		t.Fatalf("seed with sweeping off: %v", err)
	}
	if sweepEnabled(t, db, assetID) {
		t.Fatal("sweeping was enabled without being asked for")
	}

	// The operator turns it on and restarts. This is the case check-then-insert
	// would have missed.
	if err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, nil, true)}, "test-owner"); err != nil {
		t.Fatalf("re-seed with sweeping on: %v", err)
	}
	if !sweepEnabled(t, db, assetID) {
		t.Fatal("sweep_enabled was not reconciled on an existing asset state; " +
			"the lane would run and select nothing")
	}

	// And back off again — the flag tracks configuration in both directions.
	if err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, nil, false)}, "test-owner"); err != nil {
		t.Fatalf("re-seed with sweeping off: %v", err)
	}
	if sweepEnabled(t, db, assetID) {
		t.Fatal("sweep_enabled stayed on after being turned off")
	}
}

// TestAnInvalidBindingIsRefusedBeforeItReachesTheSchema. The CHECK constraints
// would catch these, but the error would name a constraint rather than the
// field, on a table whose name explains nothing about custody configuration.
func TestAnInvalidBindingIsRefusedBeforeItReachesTheSchema(t *testing.T) {
	db, blockchainID := networkFixture(t)
	for name, mutate := range map[string]func(*provisioning.SignerBinding){
		"empty profile":   func(b *provisioning.SignerBinding) { b.Profile = "" },
		"upper profile":   func(b *provisioning.SignerBinding) { b.Profile = "Local" },
		"empty scheme":    func(b *provisioning.SignerBinding) { b.DerivationScheme = "" },
		"empty address":   func(b *provisioning.SignerBinding) { b.MainAddress = "  " },
		"empty path":      func(b *provisioning.SignerBinding) { b.MainDerivationPath = "" },
		"no audit reason": func(b *provisioning.SignerBinding) { b.ChangeReason = "" },
		"coin type range": func(b *provisioning.SignerBinding) { b.CoinType = 1 << 31 },
	} {
		binding := testnetBinding()
		mutate(binding)
		err := provisioning.Seed(context.Background(), db,
			[]provisioning.Network{networkWith(blockchainID, binding, false)}, "test-owner")
		if err == nil {
			t.Fatalf("%s was accepted", name)
		}
		if !strings.Contains(err.Error(), "signer binding") {
			t.Fatalf("%s refused with %q, which does not name the binding", name, err)
		}
	}
}

func sweepEnabled(t *testing.T, db *gorm.DB, assetID uuid.UUID) bool {
	t.Helper()
	var state models.ChainAssetState
	if err := db.First(&state, "chain_asset_id = ?", assetID).Error; err != nil {
		t.Fatalf("load the asset state: %v", err)
	}
	return state.SweepEnabled
}
