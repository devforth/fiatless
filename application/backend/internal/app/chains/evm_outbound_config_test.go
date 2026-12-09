package chains

import (
	"context"
	"math/big"
	"os"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/evmoutbound"

	"github.com/google/uuid"
	"github.com/sethvargo/go-envconfig"
	"gorm.io/gorm"
)

func TestEVMOutboundConfigEnvironmentDefaultsAndOverrides(t *testing.T) {
	keys := []string{"EVM_OUTBOUND_ENABLED", "EVM_OUTBOUND_POLL_INTERVAL"}
	unsetEVMOutboundEnvironment(t, keys)

	var defaults evmOutboundConfig
	if err := envconfig.Process(context.Background(), &defaults); err != nil {
		t.Fatalf("load EVM outbound defaults: %v", err)
	}
	if defaults.Enabled || defaults.PollInterval != 0 {
		t.Fatalf("unexpected EVM outbound defaults: %#v", defaults)
	}

	t.Setenv("EVM_OUTBOUND_ENABLED", "true")
	t.Setenv("EVM_OUTBOUND_POLL_INTERVAL", "11s")
	var configured evmOutboundConfig
	if err := envconfig.Process(context.Background(), &configured); err != nil {
		t.Fatalf("load EVM outbound overrides: %v", err)
	}
	if !configured.Enabled || configured.PollInterval != 0 {
		t.Fatalf("unexpected EVM outbound overrides: %#v", configured)
	}
}

// What a console-added network's tests pay out under, as Add EVM chain stages it with the network.
func stageEVMFeePolicy(t *testing.T, db *gorm.DB, networkID uuid.UUID) {
	t.Helper()
	policy := evmoutbound.WithEstimationDefaults(1_000_000, big.NewInt(100_000_000_000), big.NewInt(1_000_000_000_000_000))
	policy.BaseFeeHeadroomBPS = 15_000
	if _, err := evmoutbound.WritePolicyRevision(db, networkID, 0, policy, "test", "staged with the network"); err != nil {
		t.Fatalf("stage the fee policy of %s: %v", networkID, err)
	}
}

// A newest revision no current check accepts, as an older release or a hand-written row could leave it.
func plantBrokenFeePolicy(t *testing.T, db *gorm.DB, networkID uuid.UUID, revision int64) {
	t.Helper()
	if err := db.Exec(`ALTER TABLE evm_fee_policies DROP CONSTRAINT IF EXISTS ck_evm_fee_policies_ceilings`).Error; err != nil {
		t.Fatalf("lift the ceiling check: %v", err)
	}
	if err := db.Exec(`
		INSERT INTO evm_fee_policies (blockchain_id, revision, gas_headroom_bps, base_fee_headroom_bps,
		       slow_fee_multiplier_bps, normal_fee_multiplier_bps, fast_fee_multiplier_bps, maximum_gas_limit,
		       maximum_fee_per_gas_atomic, maximum_total_fee_atomic, created_by, change_reason)
		VALUES (?, ?, 12000, 20000, 10000, 12000, 15000, 0, 1, 1, 'test', 'a broken override')`,
		networkID, revision).Error; err != nil {
		t.Fatalf("plant a broken fee policy: %v", err)
	}
}

func unsetEVMOutboundEnvironment(t *testing.T, keys []string) {
	t.Helper()
	for _, key := range keys {
		value, existed := os.LookupEnv(key)
		if err := os.Unsetenv(key); err != nil {
			t.Fatalf("unset %s: %v", key, err)
		}
		t.Cleanup(func() {
			if existed {
				_ = os.Setenv(key, value)
				return
			}
			_ = os.Unsetenv(key)
		})
	}
}
