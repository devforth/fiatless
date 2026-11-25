package repositories_test

import (
	"strings"
	"testing"

	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// The identity row is immutable, so each family needs its own network.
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

// Replicas on old and new code must compute the same key, or a rolling deploy splits the mutex.
func TestTheLaneLockKeyIsTheOneEveryReplicaComputes(t *testing.T) {
	t.Parallel()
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

// An unvalidated address would still take a lock, just one no other caller computes.
func TestTheLaneLockRefusesTheAddressesNoLaneMayHold(t *testing.T) {
	t.Parallel()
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

func TestTheLaneLockRefusesAnUnknownFamilyAtRuntime(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)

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
