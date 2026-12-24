package testutil

import (
	"strings"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func SeedConfirmationBlockchain(t *testing.T, db *gorm.DB, prefix, network string) uuid.UUID {
	t.Helper()

	coinID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Coin{
		ID:     coinID,
		Code:   prefix + "-coin-" + coinID.String(),
		Name:   prefix + " native",
		Symbol: strings.ToUpper(prefix),
	}).Error; err != nil {
		t.Fatalf("seed %s coin: %v", prefix, err)
	}

	chainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Chain{
		ID:           chainID,
		Code:         prefix + "-chain-" + chainID.String(),
		Name:         prefix,
		Symbol:       strings.ToUpper(prefix),
		NativeCoinID: &coinID,
		IsActive:     true,
	}).Error; err != nil {
		t.Fatalf("seed %s chain: %v", prefix, err)
	}

	blockchainID := uuid.New()
	if err := db.Omit(clause.Associations).Create(&models.Blockchain{
		ID:      blockchainID,
		ChainID: chainID,
		Name:    prefix + " " + network,
		Symbol:  strings.ToUpper(prefix),
		Network: models.BlockchainNetwork(network),
	}).Error; err != nil {
		t.Fatalf("seed %s blockchain: %v", prefix, err)
	}
	return blockchainID
}

func SeedConfirmationAllowlist(t *testing.T, db *gorm.DB, blockchainID uuid.UUID) {
	t.Helper()

	if err := db.Omit(clause.Associations).Create(&models.AssetAllowlistRevision{
		BlockchainID: blockchainID,
		Revision:     1,
		Manifest:     datatypes.JSON([]byte(`[]`)),
		ContentHash:  "sha256:confirmation-" + blockchainID.String(),
		CreatedBy:    "confirmation-persistence-test",
		ActivatedAt:  time.Now().UTC(),
	}).Error; err != nil {
		t.Fatalf("seed confirmation allowlist: %v", err)
	}
}

func CreateConfirmationPolicy(
	t *testing.T,
	db *gorm.DB,
	policyID, blockchainID uuid.UUID,
	version int64,
	required *int64,
) models.ConfirmationPolicy {
	t.Helper()

	createdAt := time.Now().UTC()
	policy := models.ConfirmationPolicy{
		ID:                        policyID,
		BlockchainID:              blockchainID,
		Version:                   version,
		RequiredConfirmationCount: required,
		CreatedBy:                 "confirmation-persistence-test",
		ChangeReason:              "versioned test policy",
		ActivatedAt:               createdAt,
		CreatedAt:                 createdAt,
	}
	if err := db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatalf("create confirmation policy %s/%d: %v", policyID, version, err)
	}
	return policy
}

// SeedConfirmationPolicy makes count the network's first policy, which the start then keeps.
func SeedConfirmationPolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, count int64) {
	t.Helper()
	policyID := uuid.New()
	CreateConfirmationPolicy(t, db, policyID, blockchainID, 1, &count)
	if err := db.Omit(clause.Associations).Create(&models.ConfirmationPolicyHead{
		BlockchainID: blockchainID, PolicyID: policyID, PolicyVersion: 1,
	}).Error; err != nil {
		t.Fatalf("point the policy head at %s: %v", policyID, err)
	}
}

// NextVersionOfThePolicy moves the head to a next version under the policy's own id, which its key allows, so a read
// joined by id alone finds two; returns the version.
func NextVersionOfThePolicy(t *testing.T, db *gorm.DB, blockchainID uuid.UUID, count int64) (version int64) {
	t.Helper()
	MustExec(t, db, `
		INSERT INTO confirmation_policies (id, blockchain_id, version, required_confirmation_count, created_by,
			change_reason, activated_at)
		SELECT policy_id, blockchain_id, policy_version + 1, ?, 'operator-console', 'a new count', now()
		  FROM confirmation_policy_heads WHERE blockchain_id = ?`, count, blockchainID)
	if err := db.Raw(`
		UPDATE confirmation_policy_heads SET policy_version = policy_version + 1 WHERE blockchain_id = ?
		RETURNING policy_version`, blockchainID).Row().Scan(&version); err != nil {
		t.Fatalf("move the policy head: %v", err)
	}
	return version
}

func NewDetectedCountTransaction(
	blockchainID, policyID uuid.UUID,
	version, required int64,
	txHash string,
) models.ChainTransaction {
	calculatedAt := time.Now().UTC()
	return models.ChainTransaction{
		ID:                         uuid.New(),
		BlockchainID:               blockchainID,
		TxHash:                     txHash,
		State:                      models.ChainTransactionStateDetected,
		EffectivePolicyID:          policyID,
		EffectivePolicyVersion:     version,
		RequiredConfirmationCount:  new(required),
		CurrentConfirmationCount:   new(int64(0)),
		RemainingConfirmationCount: new(required),
		ProgressPercent:            new(int16(0)),
		ConfirmationCalculatedAt:   calculatedAt,
		ScannerStale:               true,
		Metadata:                   datatypes.JSON([]byte(`{}`)),
		CreatedAt:                  calculatedAt,
		UpdatedAt:                  calculatedAt,
	}
}
