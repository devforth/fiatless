package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// seedLaneRuntimeIdentity gives a bare fixture blockchain the one runtime
// identity acquire_evm_address_lane_lock keys its family on. The row is
// immutable, so each family needs its own network.
func seedLaneRuntimeIdentity(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, namespace, reference string,
) {
	t.Helper()
	if err := db.Exec(`
		INSERT INTO chain_runtime_identities (
			blockchain_id, namespace, reference, activated_at, created_by, change_reason
		) VALUES (?, ?, ?, now(), 'test', 'address lane test')
	`, blockchainID, namespace, reference).Error; err != nil {
		t.Fatalf("seed a %s runtime identity: %v", namespace, err)
	}
}

// TestTheLaneLockKeyIsTheOneEveryReplicaComputes pins the advisory-lock key by
// behaviour rather than by reading the function's text.
//
// An advisory lock is a mutex only between callers that compute the SAME key.
// If a migration changed the derivation, then during a rolling deploy a replica
// on the old code and one on the new code would take different locks on the
// same address and neither would block the other: two signers on one address,
// silently. So a second session computes the key the way every deployed replica
// does -- 'evm-outbound-lane:<blockchain>:<address>', no namespace -- and must
// find it already held; the namespace-bearing spelling, the tempting edit, must
// NOT be held.
func TestTheLaneLockKeyIsTheOneEveryReplicaComputes(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	seedLaneRuntimeIdentity(t, db, fixture.BlockchainID, "eip155", "8453")
	const address = "0xab5801a7d398351b8be11c439e05c5b3259aec9b"

	holder := db.Session(&gorm.Session{NewDB: true}).Begin()
	if holder.Error != nil {
		t.Fatalf("open the lane-holding transaction: %v", holder.Error)
	}
	defer func() { _ = holder.Rollback() }()
	if err := holder.Exec(
		`SELECT acquire_evm_address_lane_lock(?, ?)`, fixture.BlockchainID, address,
	).Error; err != nil {
		t.Fatalf("take the address lane: %v", err)
	}

	contender := db.Session(&gorm.Session{NewDB: true}).Begin()
	if contender.Error != nil {
		t.Fatalf("open the contending transaction: %v", contender.Error)
	}
	defer func() { _ = contender.Rollback() }()
	tryKey := func(key string) bool {
		var granted bool
		if err := contender.Raw(
			`SELECT pg_try_advisory_xact_lock(hashtextextended(?, 0))`, key,
		).Scan(&granted).Error; err != nil {
			t.Fatalf("try the advisory lock for %q: %v", key, err)
		}
		return granted
	}
	if tryKey("evm-outbound-lane:" + fixture.BlockchainID.String() + ":" + address) {
		t.Fatal("the key every deployed replica computes is not the key the lane lock " +
			"took; a rolling deploy would run two signers on one address")
	}
	if !tryKey("evm-outbound-lane:" + fixture.BlockchainID.String() + ":eip155:" + address) {
		t.Fatal("the lane lock holds the namespace-bearing key; the key derivation changed")
	}
}

// TestTheLaneLockRefusesTheAddressesNoLaneMayHold exercises the fail-closed arms
// against real networks: a lane is granted only for the canonical stored form
// of a real address, never for a burn address, a checksummed spelling or a
// shape from another family. An unvalidated address reaching
// pg_advisory_xact_lock would take A lock -- just not one any other caller
// computes -- so the call would succeed and the mutex would not mutex.
func TestTheLaneLockRefusesTheAddressesNoLaneMayHold(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	fixture := seedOutboundAssetFixture(t, db)
	seedLaneRuntimeIdentity(t, db, fixture.BlockchainID, "eip155", "8453")
	tron := seedConfirmationBlockchain(t, db, "tronlane", "testnet")
	seedLaneRuntimeIdentity(t, db, tron, "tron", "0x2b6653dc")

	for _, probe := range []struct {
		name    string
		network uuid.UUID
		address string
		refusal string // empty means the lane must be granted
	}{
		{"a canonical EVM address", fixture.BlockchainID,
			"0xab5801a7d398351b8be11c439e05c5b3259aec9b", ""},
		{"a checksummed EVM address", fixture.BlockchainID,
			"0xAb5801a7D398351b8bE11C439e05C5B3259aeC9B", "canonical lowercase form"},
		{"the EVM burn address", fixture.BlockchainID,
			"0x0000000000000000000000000000000000000000", "invalid eip155 address lane identity"},
		{"a Tron-shaped lowercase string on an EVM network", fixture.BlockchainID,
			"tr7nhqjekqxgtci8q8zy4pl8otszgjlj6t", "invalid eip155 address lane identity"},
		{"a mixed-case Tron address", tron, "TR7NHqjeKQxGTCi8q8ZY4pL8otSzgjLj6t", ""},
		{"the Tron burn address", tron,
			"T9yD14Nj9j7xAB4dbGeiX9h8unkKHxuWwb", "invalid tron address lane identity"},
	} {
		err := db.Exec(
			`SELECT acquire_evm_address_lane_lock(?, ?)`, probe.network, probe.address,
		).Error
		switch {
		case probe.refusal == "" && err != nil:
			t.Errorf("%s was refused: %v", probe.name, err)
		case probe.refusal != "" && err == nil:
			t.Errorf("%s was granted a lane", probe.name)
		case probe.refusal != "" &&
			(postgresCode(err) != "23514" || !strings.Contains(err.Error(), probe.refusal)):
			t.Errorf("%s was refused for the wrong reason: %v", probe.name, err)
		}
	}
}

// TestTheLaneLockRefusesAnUnknownFamilyAtRuntime exercises the fail-closed arm
// against a real network rather than reading the function's text.
func TestTheLaneLockRefusesAnUnknownFamilyAtRuntime(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	// A blockchain with no runtime identity at all: the lock must refuse rather
	// than lock on an unvalidated string.
	err := db.Exec(
		`SELECT acquire_evm_address_lane_lock(?, ?)`,
		uuid.New(), "0xab5801a7d398351b8be11c439e05c5b3259aec9b",
	).Error
	if err == nil {
		t.Fatal("the lane lock accepted a network with no runtime identity")
	}
	if !strings.Contains(err.Error(), "runtime identity") {
		t.Fatalf("refused for the wrong reason: %v", err)
	}
}
