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

// seedSolanaSweepNetwork provisions one canonical Solana network through the
// REAL seeder, and returns its blockchain id.
//
// It goes through provisioning.Seed rather than inserting a
// chain_runtime_identities row directly. That row is immutable and is what every
// family-scoped query keys on, so a test that hand-wrote one could disagree with
// what a deployment actually provisions and prove nothing about the deployed
// lane.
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
		// Deliberately false. This test is about the address lane mutex, and the
		// mutex must admit the family before any capability flag is worth
		// flipping -- that ordering is the whole point.
		SweepEnabled: false,
	}}, "solana-sweep-lane-test"); err != nil {
		t.Fatalf("provision the canonical Solana network: %v", err)
	}
	return blockchainID
}

// TestTheAddressLaneMutexAdmitsSolana is rejection reason one, tested at
// runtime rather than by reading the function's text.
//
// acquire_evm_address_lane_lock is the mutex every sweep reservation takes. Its
// ELSE arm fails closed, so before migration 86 every Solana reservation aborted
// with 23514 'address lane does not support namespace solana' -- which reads
// like a validation bug in the caller rather than "this chain was never
// admitted". No amount of Go could have got past it: this is the database half,
// and the first attempt at this lane shipped without it.
func TestTheAddressLaneMutexAdmitsSolana(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	blockchainID := seedSolanaSweepNetwork(t, db)

	// A real base58 pubkey, mixed case. Accepting it is also the proof that the
	// family does NOT fold case: the EVM arm requires the canonical lowercase
	// form, and applying that rule here would refuse every Solana address, since
	// a base58 pubkey is mixed-case by construction.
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
		// It must be refused by the ADDRESS identity rule, not by something
		// incidental -- a negative test that passes on an unrelated failure
		// proves nothing about what the lane admits.
		if !strings.Contains(err.Error(), "invalid solana address lane identity") {
			t.Errorf("%s was refused for an unrelated reason: %v", name, err)
		}
	}
}

// TestTheSolanaAddressLaneIsAMutex proves the lock actually excludes, rather
// than merely being callable.
//
// A validation function that returns without taking a lock reads as success at
// every call site: reservations proceed, nothing errors, and two workers sign
// from one address. The only way to tell the difference is to hold it from one
// session and watch a second session block.
//
// lock_timeout turns "blocks forever" into a deterministic 55P03 in fifty
// milliseconds, so this stays a fast test rather than a flaky one.
func TestTheSolanaAddressLaneIsAMutex(t *testing.T) {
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

	// The SAME address, from another session: must not be granted.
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

	// A DIFFERENT address on the same network must still be free, or the lane
	// would be a per-network mutex and would serialise every deposit wallet
	// behind one another.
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

// takeSolanaLaneLock calls the mutex inside a transaction that is always rolled
// back. pg_advisory_xact_lock releases at commit or rollback, so nothing leaks
// between cases.
//
// The sentinel is what forces the rollback on the SUCCESS path, and it is
// unwrapped here rather than returned: a caller that saw it would read a granted
// lock as a refusal, which is precisely the direction this whole file is testing
// against.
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

// errRollbackSolanaLaneProbe unwinds a successful probe without committing.
var errRollbackSolanaLaneProbe = errors.New("solana lane probe rollback")
