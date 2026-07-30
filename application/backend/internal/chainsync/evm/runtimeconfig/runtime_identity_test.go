package runtimeconfig_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/evm/runtimeconfig"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestLoadEVMRuntimeIdentityReturnsExactActiveBinding(t *testing.T) {
	fixture := newNetworkFixture(t)
	insertRuntimeIdentity(
		t, fixture.db, fixture.blockchainID,
		runtimeconfig.EVMRuntimeIdentityNamespace, "56", time.Now().UTC().Add(-time.Second),
	)

	chainID, err := runtimeconfig.LoadEVMRuntimeIdentity(
		context.Background(), fixture.db, fixture.blockchainID,
	)
	if err != nil {
		t.Fatalf("load EVM runtime identity: %v", err)
	}
	if chainID != 56 {
		t.Fatalf("EVM runtime chain ID = %d, want 56", chainID)
	}
}

func TestLoadEVMRuntimeIdentityRequiresPresentActiveEIP155Binding(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		fixture := newNetworkFixture(t)
		_, err := runtimeconfig.LoadEVMRuntimeIdentity(
			context.Background(), fixture.db, fixture.blockchainID,
		)
		if err == nil || !strings.Contains(err.Error(), "missing or inactive") {
			t.Fatalf("missing runtime identity error = %v", err)
		}
	})

	t.Run("inactive", func(t *testing.T) {
		fixture := newNetworkFixture(t)
		insertRuntimeIdentity(
			t, fixture.db, fixture.blockchainID,
			runtimeconfig.EVMRuntimeIdentityNamespace, "1", time.Now().UTC().Add(time.Hour),
		)
		_, err := runtimeconfig.LoadEVMRuntimeIdentity(
			context.Background(), fixture.db, fixture.blockchainID,
		)
		if err == nil || !strings.Contains(err.Error(), "missing or inactive") {
			t.Fatalf("inactive runtime identity error = %v", err)
		}
	})

	t.Run("wrong namespace", func(t *testing.T) {
		fixture := newNetworkFixture(t)
		insertRuntimeIdentity(
			t, fixture.db, fixture.blockchainID,
			"bip122", "000000000019d668", time.Now().UTC().Add(-time.Second),
		)
		_, err := runtimeconfig.LoadEVMRuntimeIdentity(
			context.Background(), fixture.db, fixture.blockchainID,
		)
		if err == nil || !strings.Contains(err.Error(), `namespace "bip122", want "eip155"`) {
			t.Fatalf("wrong runtime namespace error = %v", err)
		}
	})
}

func TestLoadEVMRuntimeIdentityRejectsNoncanonicalOrOverflowReference(t *testing.T) {
	tests := []struct {
		name      string
		reference string
	}{
		{name: "leading zero", reference: "01"},
		{name: "zero", reference: "0"},
		{name: "negative", reference: "-1"},
		{name: "nondigit", reference: "ethereum"},
		{name: "int64 overflow", reference: "9223372036854775808"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newNetworkFixture(t)
			insertRuntimeIdentity(
				t, fixture.db, fixture.blockchainID,
				runtimeconfig.EVMRuntimeIdentityNamespace, test.reference,
				time.Now().UTC().Add(-time.Second),
			)
			_, err := runtimeconfig.LoadEVMRuntimeIdentity(
				context.Background(), fixture.db, fixture.blockchainID,
			)
			if err == nil || !strings.Contains(err.Error(), "noncanonical positive int64 reference") {
				t.Fatalf("reference %q error = %v", test.reference, err)
			}
		})
	}
}

func TestChainRuntimeIdentityIsOneToOneAndImmutable(t *testing.T) {
	t.Run("protocol identity belongs to one UUID", func(t *testing.T) {
		fixture := newNetworkFixture(t)
		secondID := insertSiblingBlockchain(t, fixture.db, fixture.blockchainID)
		insertRuntimeIdentity(
			t, fixture.db, fixture.blockchainID,
			runtimeconfig.EVMRuntimeIdentityNamespace, "56", time.Now().UTC().Add(-time.Second),
		)
		duplicate := runtimeIdentityRecord(
			secondID, runtimeconfig.EVMRuntimeIdentityNamespace, "56", time.Now().UTC().Add(-time.Second),
		)
		if err := fixture.db.Omit(clause.Associations).Create(&duplicate).Error; err == nil {
			t.Fatal("duplicate protocol identity unexpectedly bound to a second blockchain UUID")
		}
	})

	t.Run("UUID belongs to one protocol identity", func(t *testing.T) {
		fixture := newNetworkFixture(t)
		insertRuntimeIdentity(
			t, fixture.db, fixture.blockchainID,
			runtimeconfig.EVMRuntimeIdentityNamespace, "1", time.Now().UTC().Add(-time.Second),
		)
		duplicate := runtimeIdentityRecord(
			fixture.blockchainID, runtimeconfig.EVMRuntimeIdentityNamespace, "10",
			time.Now().UTC().Add(-time.Second),
		)
		if err := fixture.db.Omit(clause.Associations).Create(&duplicate).Error; err == nil {
			t.Fatal("blockchain UUID unexpectedly accepted a second protocol identity")
		}
	})

	t.Run("update and delete are rejected", func(t *testing.T) {
		fixture := newNetworkFixture(t)
		insertRuntimeIdentity(
			t, fixture.db, fixture.blockchainID,
			runtimeconfig.EVMRuntimeIdentityNamespace, "137", time.Now().UTC().Add(-time.Second),
		)
		if err := fixture.db.Model(&models.ChainRuntimeIdentity{}).
			Where("blockchain_id = ?", fixture.blockchainID).
			Update("reference", "1").Error; err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Fatalf("runtime identity update error = %v", err)
		}
		if err := fixture.db.Where("blockchain_id = ?", fixture.blockchainID).
			Delete(&models.ChainRuntimeIdentity{}).Error; err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Fatalf("runtime identity delete error = %v", err)
		}
		chainID, err := runtimeconfig.LoadEVMRuntimeIdentity(
			context.Background(), fixture.db, fixture.blockchainID,
		)
		if err != nil || chainID != 137 {
			t.Fatalf("immutable runtime identity after rejected mutations = %d, err %v", chainID, err)
		}
	})
}

func TestChainRuntimeIdentityRequiresCanonicalAuditEvidence(t *testing.T) {
	tests := []struct {
		name   string
		mutate func(*models.ChainRuntimeIdentity)
	}{
		{name: "missing actor", mutate: func(identity *models.ChainRuntimeIdentity) { identity.CreatedBy = " " }},
		{name: "missing reason", mutate: func(identity *models.ChainRuntimeIdentity) { identity.ChangeReason = "" }},
		{name: "activation before creation", mutate: func(identity *models.ChainRuntimeIdentity) {
			identity.ActivatedAt = identity.CreatedAt.Add(-time.Second)
		}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			fixture := newNetworkFixture(t)
			identity := runtimeIdentityRecord(
				fixture.blockchainID, runtimeconfig.EVMRuntimeIdentityNamespace, "1",
				time.Now().UTC().Add(time.Second),
			)
			test.mutate(&identity)
			if err := fixture.db.Omit(clause.Associations).Create(&identity).Error; err == nil {
				t.Fatal("runtime identity without canonical activation audit unexpectedly succeeded")
			}
		})
	}
}

func TestLoadEVMRuntimeIdentityHonorsContextAndInputs(t *testing.T) {
	fixture := newNetworkFixture(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := runtimeconfig.LoadEVMRuntimeIdentity(ctx, fixture.db, fixture.blockchainID); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled runtime identity load error = %v", err)
	}
	if _, err := runtimeconfig.LoadEVMRuntimeIdentity(nil, fixture.db, fixture.blockchainID); err == nil {
		t.Fatal("nil-context runtime identity load unexpectedly succeeded")
	}
	if _, err := runtimeconfig.LoadEVMRuntimeIdentity(context.Background(), nil, fixture.blockchainID); err == nil {
		t.Fatal("nil-database runtime identity load unexpectedly succeeded")
	}
	if _, err := runtimeconfig.LoadEVMRuntimeIdentity(context.Background(), fixture.db, uuid.Nil); err == nil {
		t.Fatal("nil-blockchain runtime identity load unexpectedly succeeded")
	}
}

// TestInstallingChainRuntimeIdentityBindsNoChainImplicitly.
//
// This used to seed a binding, roll version 9 down and up, and check the row did not
// come back. The version boundary is gone, but the property is not, and it is the
// same one either way: NOTHING may write a CAIP-2 binding except an operator doing it
// explicitly.
//
// An implicit binding is the dangerous outcome. A blockchain row that inherited a
// chain ID it was never assigned would let the EVM lane sign for the wrong chain
// while looking correctly configured — so the schema must leave a network unbound,
// and the loader must fail closed on it rather than guess.
func TestInstallingChainRuntimeIdentityBindsNoChainImplicitly(t *testing.T) {
	fixture := newNetworkFixture(t)

	assertRuntimeIdentitySchema(t, fixture.db, true)
	var count int64
	if err := fixture.db.Model(&models.ChainRuntimeIdentity{}).Count(&count).Error; err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("a fresh install seeded %d runtime identity bindings; a network must "+
			"start unbound", count)
	}
	if _, err := runtimeconfig.LoadEVMRuntimeIdentity(
		context.Background(), fixture.db, fixture.blockchainID,
	); err == nil || !strings.Contains(err.Error(), "missing or inactive") {
		t.Fatalf("post-roundtrip unbound identity error = %v", err)
	}
	insertRuntimeIdentity(
		t, fixture.db, fixture.blockchainID,
		runtimeconfig.EVMRuntimeIdentityNamespace, "8453", time.Now().UTC().Add(-time.Second),
	)
	if chainID, err := runtimeconfig.LoadEVMRuntimeIdentity(
		context.Background(), fixture.db, fixture.blockchainID,
	); err != nil || chainID != 8453 {
		t.Fatalf("post-roundtrip explicit binding = %d, err %v", chainID, err)
	}
}

func insertRuntimeIdentity(
	t *testing.T,
	db *gorm.DB,
	blockchainID uuid.UUID,
	namespace string,
	reference string,
	activatedAt time.Time,
) models.ChainRuntimeIdentity {
	t.Helper()
	identity := runtimeIdentityRecord(blockchainID, namespace, reference, activatedAt)
	if err := db.Omit(clause.Associations).Create(&identity).Error; err != nil {
		t.Fatalf("insert runtime identity %s:%s: %v", namespace, reference, err)
	}
	return identity
}

func runtimeIdentityRecord(
	blockchainID uuid.UUID,
	namespace string,
	reference string,
	activatedAt time.Time,
) models.ChainRuntimeIdentity {
	createdAt := time.Now().UTC().Add(-time.Second).Truncate(time.Microsecond)
	activatedAt = activatedAt.UTC().Truncate(time.Microsecond)
	if activatedAt.Before(createdAt) {
		createdAt = activatedAt
	}
	return models.ChainRuntimeIdentity{
		BlockchainID: blockchainID, Namespace: namespace, Reference: reference,
		ActivatedAt: activatedAt, CreatedBy: "runtime-identity-test",
		ChangeReason: "explicit protocol identity fixture", CreatedAt: createdAt,
	}
}

func insertSiblingBlockchain(t *testing.T, db *gorm.DB, existingID uuid.UUID) uuid.UUID {
	t.Helper()
	var existing models.Blockchain
	if err := db.First(&existing, "id = ?", existingID).Error; err != nil {
		t.Fatalf("load existing blockchain: %v", err)
	}
	now := time.Now().UTC().Truncate(time.Microsecond)
	blockchainID := uuid.New()
	sibling := models.Blockchain{
		ID: blockchainID, ChainID: existing.ChainID, Name: "Runtime Identity Sibling", Symbol: "RIS",
		Network:   models.BlockchainNetwork("RID_" + strings.ToUpper(uuid.NewString()[:8])),
		CreatedAt: now, UpdatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&sibling).Error; err != nil {
		t.Fatalf("insert sibling blockchain: %v", err)
	}
	return blockchainID
}

func assertRuntimeIdentitySchema(t *testing.T, db *gorm.DB, want bool) {
	t.Helper()
	var table, function bool
	if err := db.Raw(
		"SELECT to_regclass('public.chain_runtime_identities') IS NOT NULL",
	).Scan(&table).Error; err != nil {
		t.Fatal(err)
	}
	if err := db.Raw(
		"SELECT to_regprocedure('reject_chain_runtime_identity_mutation()') IS NOT NULL",
	).Scan(&function).Error; err != nil {
		t.Fatal(err)
	}
	if table != want || function != want {
		t.Fatalf("runtime identity schema table/function = %v/%v, want %v/%v", table, function, want, want)
	}
}
