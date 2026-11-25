package repositories_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestCanonicalWriterExpectedPolicyRejectsHeadDriftBeforeEmptyOrMonetaryProgress(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	network := newCanonicalWriterNetwork(t, db, "writer-policy-pin")
	writer, err := canonical.NewWriter(db,
		canonical.WithExpectedConfirmationPolicy(network.blockchainID, network.policyID, 1),
	)
	if err != nil {
		t.Fatal(err)
	}

	empty := canonical.Batch{
		BlockchainID: network.blockchainID, AllowlistRevision: 1,
		Source: models.ChainEventSourceIndexer, Provider: "etherscan_v2",
		Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional,
		ObservationMeta: []byte(`{"page":1}`), Transactions: []canonical.Transaction{},
	}
	if _, err := writer.Write(context.Background(), empty); err != nil {
		t.Fatalf("write empty batch before policy drift: %v", err)
	}

	activateCanonicalWriterPolicyVersion(t, db, network, 2, 19)

	if _, err := writer.Write(context.Background(), empty); !errors.Is(err, canonical.ErrInvalidBatch) ||
		!strings.Contains(err.Error(), "confirmation policy head drifted") {
		t.Fatalf("empty batch policy drift error = %v", err)
	}

	monetary := network.transferBatch(t, "policy-drift", 1,
		"0x"+strings.Repeat("11", 20), "0x"+strings.Repeat("22", 20), "1")
	if _, err := writer.Write(context.Background(), monetary); !errors.Is(err, canonical.ErrInvalidBatch) ||
		!strings.Contains(err.Error(), "confirmation policy head drifted") {
		t.Fatalf("monetary batch policy drift error = %v", err)
	}
	var transactions int64
	if err := db.Model(&models.ChainTransaction{}).
		Where("blockchain_id = ? AND tx_hash = ?", network.blockchainID, monetary.Transactions[0].TxHash).
		Count(&transactions).Error; err != nil {
		t.Fatal(err)
	}
	if transactions != 0 {
		t.Fatalf("policy drift committed %d transactions", transactions)
	}
}

func TestCanonicalWriterExpectedPolicyOptionFailsClosed(t *testing.T) {
	t.Parallel()
	db := testutil.NewPostgresDB(t)
	networkID := uuid.New()
	policyID := uuid.New()

	cases := []struct {
		name    string
		options []canonical.Option
	}{
		{name: "missing network", options: []canonical.Option{
			canonical.WithExpectedConfirmationPolicy(uuid.Nil, policyID, 1),
		}},
		{name: "missing policy", options: []canonical.Option{
			canonical.WithExpectedConfirmationPolicy(networkID, uuid.Nil, 1),
		}},
		{name: "nonpositive version", options: []canonical.Option{
			canonical.WithExpectedConfirmationPolicy(networkID, policyID, 0),
		}},
		{name: "duplicate network", options: []canonical.Option{
			canonical.WithExpectedConfirmationPolicy(networkID, policyID, 1),
			canonical.WithExpectedConfirmationPolicy(networkID, policyID, 1),
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := canonical.NewWriter(db, tc.options...); !errors.Is(err, canonical.ErrInvalidBatch) {
				t.Fatalf("option error = %v", err)
			}
		})
	}
}

func activateCanonicalWriterPolicyVersion(
	t *testing.T,
	db *gorm.DB,
	network canonicalWriterNetwork,
	version int64,
	required int64,
) {
	t.Helper()
	now := time.Now().UTC().Truncate(time.Microsecond)
	policy := models.ConfirmationPolicy{
		ID: network.policyID, BlockchainID: network.blockchainID, Version: version,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "canonical-writer-test", ChangeReason: "policy drift test",
		ActivatedAt: now, CreatedAt: now,
	}
	if err := db.Omit(clause.Associations).Create(&policy).Error; err != nil {
		t.Fatalf("seed replacement confirmation policy: %v", err)
	}
	if err := db.Model(&models.ConfirmationPolicyHead{}).
		Where("blockchain_id = ?", network.blockchainID).
		Updates(map[string]any{
			"policy_id": network.policyID, "policy_version": version,
			"activated_by": "canonical-writer-test", "activation_reason": "policy drift test",
			"activated_at": now, "updated_at": now,
		}).Error; err != nil {
		t.Fatalf("activate replacement confirmation policy: %v", err)
	}
}
