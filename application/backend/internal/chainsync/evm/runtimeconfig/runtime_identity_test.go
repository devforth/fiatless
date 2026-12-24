package runtimeconfig_test

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/evm/runtimeconfig"
	"github.com/devforth/fiatless/application/backend/internal/models"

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

func TestLoadEVMRuntimeIdentityRequiresPresentEIP155Binding(t *testing.T) {
	t.Run("missing", func(t *testing.T) {
		fixture := newNetworkFixture(t)
		_, err := runtimeconfig.LoadEVMRuntimeIdentity(
			context.Background(), fixture.db, fixture.blockchainID,
		)
		if err == nil || !strings.Contains(err.Error(), "is missing") {
			t.Fatalf("missing runtime identity error = %v", err)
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
	activatedAt = activatedAt.UTC().Truncate(time.Microsecond)
	return models.ChainRuntimeIdentity{
		BlockchainID: blockchainID, Namespace: namespace, Reference: reference,
		ActivatedAt: activatedAt, CreatedBy: "runtime-identity-test",
		ChangeReason: "explicit protocol identity fixture",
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
		CreatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&sibling).Error; err != nil {
		t.Fatalf("insert sibling blockchain: %v", err)
	}
	return blockchainID
}
