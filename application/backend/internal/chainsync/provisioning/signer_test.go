package provisioning_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"

	"fiatless/internal/chainsync/provisioning"
	"fiatless/internal/models"
	"fiatless/internal/testutil"
)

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
		MainAddress:        "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7",
		MainDerivationPath: "m/44'/195'/0'/0/0",
		Mainnet:            false, ChangeReason: "initial Tron custody binding",
	}
}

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
	if binding.MainAddress != "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7" {
		t.Fatalf("bound address = %q", binding.MainAddress)
	}
	if binding.CoinType != 195 || binding.DerivationScheme != "bip44" {
		t.Fatalf("bound coin type %d scheme %q", binding.CoinType, binding.DerivationScheme)
	}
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

func TestAChangedCustodyIdentityIsRefused(t *testing.T) {
	db, blockchainID := networkFixture(t)
	if err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, testnetBinding(), false)},
		"test-owner"); err != nil {
		t.Fatalf("seed the original binding: %v", err)
	}

	for name, mutate := range map[string]func(*provisioning.SignerBinding){
		"different address": func(b *provisioning.SignerBinding) {
			b.MainAddress = "T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb"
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

	var binding models.ChainSignerBinding
	if err := db.First(&binding, "blockchain_id = ?", blockchainID).Error; err != nil {
		t.Fatalf("load the binding: %v", err)
	}
	if binding.MainAddress != "TLa2f6VPqDgRE67v1736s7bJ8Ray5wYjU7" {
		t.Fatalf("the stored binding was overwritten: %q", binding.MainAddress)
	}
}

// A nil Signer must stay valid: EVM binds elsewhere and deposit-only networks need none.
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

// Check-then-insert alone would keep sweep_enabled false if sweeping is enabled after first boot.
func TestSweepEnabledIsProvisionedAndReconciled(t *testing.T) {
	db, blockchainID := networkFixture(t)
	assetID := provisioning.DeriveCanonicalAssetID(blockchainID, "native")

	if err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, nil, false)}, "test-owner"); err != nil {
		t.Fatalf("seed with sweeping off: %v", err)
	}
	if sweepEnabled(t, db, assetID) {
		t.Fatal("sweeping was enabled without being asked for")
	}

	if err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, nil, true)}, "test-owner"); err != nil {
		t.Fatalf("re-seed with sweeping on: %v", err)
	}
	if !sweepEnabled(t, db, assetID) {
		t.Fatal("sweep_enabled was not reconciled on an existing asset state; " +
			"the lane would run and select nothing")
	}

	if err := provisioning.Seed(context.Background(), db,
		[]provisioning.Network{networkWith(blockchainID, nil, false)}, "test-owner"); err != nil {
		t.Fatalf("re-seed with sweeping off: %v", err)
	}
	if sweepEnabled(t, db, assetID) {
		t.Fatal("sweep_enabled stayed on after being turned off")
	}
}

// The CHECKs would catch these too, but name a constraint instead of the field.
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

// Readers select activated_at <= their clock: a host ahead of the database would leave a new network inactive.
func TestProvisioningActivatesOnTheDatabaseClock(t *testing.T) {
	db, blockchainID := networkFixture(t)
	runtime, err := gorm.Open(postgres.Open(testutil.PostgresRoleDSN(t, db, testutil.PostgresRuntimeRole)), &gorm.Config{})
	if err != nil {
		t.Fatal(err)
	}
	pool, err := runtime.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	outer := runtime.Begin()
	defer outer.Rollback()
	var started time.Time
	if err := outer.Raw("SELECT CURRENT_TIMESTAMP").Scan(&started).Error; err != nil {
		t.Fatal(err)
	}
	// The process clock moves on; the transaction's database time does not.
	testutil.MustExec(t, outer, "SELECT pg_sleep(0.05)")
	if err := provisioning.Seed(context.Background(), outer,
		[]provisioning.Network{networkWith(blockchainID, testnetBinding(), false)}, "test-owner"); err != nil {
		t.Fatalf("seed: %v", err)
	}
	if err := outer.Commit().Error; err != nil {
		t.Fatalf("commit: %v", err)
	}

	var stamps []struct {
		Name string    `gorm:"column:name"`
		At   time.Time `gorm:"column:at"`
	}
	if err := db.Raw(`
		SELECT 'runtime identity' AS name, activated_at AS at FROM chain_runtime_identities WHERE blockchain_id = @id
		UNION ALL SELECT 'allowlist revision', activated_at FROM asset_allowlist_revisions WHERE blockchain_id = @id
		UNION ALL SELECT 'confirmation policy', activated_at FROM confirmation_policies WHERE blockchain_id = @id
		UNION ALL SELECT 'policy head', activated_at FROM confirmation_policy_heads WHERE blockchain_id = @id
		UNION ALL SELECT 'signer binding', activated_at FROM chain_signer_bindings WHERE blockchain_id = @id
	`, map[string]any{"id": blockchainID}).Scan(&stamps).Error; err != nil {
		t.Fatal(err)
	}
	if len(stamps) != 5 {
		t.Fatalf("read %d activations, want 5: %+v", len(stamps), stamps)
	}
	for _, stamp := range stamps {
		if !stamp.At.Equal(started) {
			t.Errorf("%s activated_at = %s, want the database time %s", stamp.Name, stamp.At.UTC(), started.UTC())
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
