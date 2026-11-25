package evmsweep

import (
	"context"
	"errors"
	"strings"
	"testing"

	"fiatless/internal/chainsync/provisioning"
	solanaruntime "fiatless/internal/chainsync/solana/runtime"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// seedSolanaSweepNetwork uses the real seeder: a hand-written runtime identity could disagree with a deployment.
func seedSolanaSweepNetwork(t *testing.T, db *gorm.DB) uuid.UUID {
	t.Helper()
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	suffix := blockchainID.String()[:8]

	testutil.MustExec(t, db, `
		INSERT INTO coins (id, code, name, symbol, is_active)
		VALUES (?, ?, 'Solana', 'SOL', true)`, coinID, "sol-"+suffix)
	testutil.MustExec(t, db, `
		INSERT INTO chains (id, code, name, symbol, native_coin_id, is_active)
		VALUES (?, ?, 'Solana', 'SOL', ?, true)`, chainID, "solana-"+suffix, coinID)
	testutil.MustExec(t, db, `
		INSERT INTO blockchains (id, chain_id, name, symbol, network)
		VALUES (?, ?, 'Solana sweep lane test', 'SOL', ?)`,
		blockchainID, chainID, string(models.SolanaDevnet))

	if err := provisioning.Seed(context.Background(), db, []provisioning.Network{{
		BlockchainID:          blockchainID,
		Namespace:             solanaruntime.Namespace,
		Reference:             solanaruntime.DevnetReference,
		NativeDecimals:        solanaruntime.NativeDecimals,
		RequiredConfirmations: 1,
		ProvisioningReason:    "solana sweep lane test",
		VerificationSource:    "test",
		// Deliberately false: the mutex must admit the family before any capability matters.
		SweepEnabled: false,
	}}, "solana-sweep-lane-test"); err != nil {
		t.Fatalf("provision the canonical Solana network: %v", err)
	}
	return blockchainID
}

// acquire_evm_address_lane_lock fails closed (23514) for any namespace it does not admit.
func TestTheAddressLaneMutexAdmitsSolana(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	blockchainID := seedSolanaSweepNetwork(t, db)

	// Mixed case on purpose: the EVM arm's lowercase rule would refuse every Solana pubkey.
	if err := takeSolanaLaneLock(db, blockchainID, solanaSchemaTestPubkey); err != nil {
		t.Fatalf("the address lane refused a canonical Solana pubkey: %v", err)
	}

	for name, address := range map[string]string{
		"the Solana incinerator":     solanaSchemaIncinerator,
		"the Solana system program":  solanaSchemaSystemProgram,
		"a Tron address":             solanaSchemaTronAddress,
		"an EVM address":             solanaSchemaEVMAddress,
		"a Tron-length base58 value": solanaSchemaTronShapedB58,
		"an empty address":           "",
	} {
		err := takeSolanaLaneLock(db, blockchainID, address)
		if err == nil {
			t.Errorf("the Solana address lane accepted %s (%q)", name, address)
			continue
		}
		if !strings.Contains(err.Error(), "invalid solana address lane identity") {
			t.Errorf("%s was refused for an unrelated reason: %v", name, err)
		}
	}
}

// lock_timeout turns a blocked second session into a fast, deterministic 55P03.
func TestTheSolanaAddressLaneIsAMutex(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	blockchainID := seedSolanaSweepNetwork(t, db)

	holder := db.Session(&gorm.Session{NewDB: true}).Begin()
	if holder.Error != nil {
		t.Fatalf("open the holding transaction: %v", holder.Error)
	}
	defer func() { _ = holder.Rollback() }()
	if err := holder.Exec(
		`SELECT acquire_evm_address_lane_lock(?, ?)`,
		blockchainID, solanaSchemaTestPubkey,
	).Error; err != nil {
		t.Fatalf("the first session could not take the Solana lane: %v", err)
	}

	contended := db.Session(&gorm.Session{NewDB: true}).Begin()
	if contended.Error != nil {
		t.Fatalf("open the contending transaction: %v", contended.Error)
	}
	defer func() { _ = contended.Rollback() }()
	if err := contended.Exec(`SET LOCAL lock_timeout = '50ms'`).Error; err != nil {
		t.Fatalf("set the lock timeout: %v", err)
	}
	err := contended.Exec(
		`SELECT acquire_evm_address_lane_lock(?, ?)`,
		blockchainID, solanaSchemaTestPubkey,
	).Error
	if err == nil {
		t.Fatal("two sessions hold the Solana address lane for one address at once; " +
			"the lock validates but does not exclude")
	}
	if !strings.Contains(err.Error(), "lock timeout") &&
		!strings.Contains(err.Error(), "55P03") {
		t.Fatalf("the contending session failed for an unrelated reason: %v", err)
	}
	_ = contended.Rollback()

	// A different address must stay free, or the lock serialises the whole network.
	other := db.Session(&gorm.Session{NewDB: true}).Begin()
	if other.Error != nil {
		t.Fatalf("open the third transaction: %v", other.Error)
	}
	defer func() { _ = other.Rollback() }()
	if err := other.Exec(`SET LOCAL lock_timeout = '50ms'`).Error; err != nil {
		t.Fatalf("set the lock timeout: %v", err)
	}
	if err := other.Exec(
		`SELECT acquire_evm_address_lane_lock(?, ?)`,
		blockchainID, solanaSchemaTestProgram,
	).Error; err != nil {
		t.Fatalf("a second Solana address on the same network was blocked: %v", err)
	}
}

// takeSolanaLaneLock always rolls back; the sentinel that forces it on success is swallowed, not returned.
func takeSolanaLaneLock(db *gorm.DB, blockchainID uuid.UUID, address string) error {
	err := db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(
			`SELECT acquire_evm_address_lane_lock(?, ?)`, blockchainID, address,
		).Error; err != nil {
			return err
		}
		return errRollbackSolanaLaneProbe
	})
	if errors.Is(err, errRollbackSolanaLaneProbe) {
		return nil
	}
	return err
}

var errRollbackSolanaLaneProbe = errors.New("solana lane probe rollback")
