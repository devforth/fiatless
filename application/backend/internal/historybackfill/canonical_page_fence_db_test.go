package historybackfill_test

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/chainsync/canonical"
	"fiatless/internal/historybackfill"
	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
)

// The fence on the live chain refuses what it cannot check; an empty page needs no checkpoint at all.
func TestTheHistoryPageFenceRefusesWhatItCannotCheck(t *testing.T) {
	fixture := newEnrollmentFixture(t)
	now := time.Now().UTC()
	required := int64(1)
	policyID := uuid.New()
	mustCreate(t, fixture.db, &models.ConfirmationPolicy{
		ID: policyID, BlockchainID: fixture.blockchainID, Version: 1,
		Mode: models.ConfirmationPolicyModeCount, RequiredConfirmationCount: &required,
		CreatedBy: "fence-test", ChangeReason: "fence fixture", ActivatedAt: now, CreatedAt: now,
	})
	mustCreate(t, fixture.db, &models.ConfirmationPolicyHead{
		BlockchainID: fixture.blockchainID, PolicyID: policyID, PolicyVersion: 1,
		ActivatedBy: "fence-test", ActivationReason: "fence fixture", ActivatedAt: now, CreatedAt: now, UpdatedAt: now,
	})
	hash := "0x" + strings.Repeat("cd", 32)
	mustCreate(t, fixture.db, &models.ChainBlock{
		ID: uuid.New(), BlockchainID: fixture.blockchainID, Position: 100, BlockHash: &hash, BlockTime: &now,
		Status: models.ChainBlockStatusCanonical, Finality: models.ChainFinalityProvisional,
		Metadata: datatypes.JSON([]byte(`{}`)),
	})
	writer, err := canonical.NewWriter(fixture.db)
	if err != nil {
		t.Fatal(err)
	}
	pages, err := historybackfill.NewCanonicalPageWriter(writer)
	if err != nil {
		t.Fatal(err)
	}
	page := func(boundary string, read ...canonical.BlockReference) error {
		job := historybackfill.Job{ID: uuid.New(), BlockchainID: fixture.blockchainID, AllowlistRevision: 1,
			Provider: "etherscan_v2", FrozenUpperBoundary: historybackfill.Boundary(boundary)}
		return fixture.db.Transaction(func(tx *gorm.DB) error {
			return pages.WriteHistoryPage(context.Background(), tx, job, historybackfill.Page{Read: read,
				Payload: canonical.Batch{BlockchainID: fixture.blockchainID, AllowlistRevision: 1,
					Source: models.ChainEventSourceIndexer, Provider: "etherscan_v2",
					Status: models.ChainEventStatusObserved, Finality: models.ChainFinalityProvisional}})
		})
	}
	const live = `{"position": 100, "checkpoint_stream": "live:evm:canonical:v1"}`
	held := canonical.BlockReference{Position: 100, Hash: hash}

	if err := page(live, held); err != nil {
		t.Fatalf("a read of the block the scanner holds was refused: %v", err)
	}
	if err := page(`{"position": 100}`); err != nil {
		t.Fatalf("a page that read no block needs no checkpoint, yet: %v", err)
	}
	if err := page(live, canonical.BlockReference{Position: 100}); !errors.Is(err, historybackfill.ErrInvalidPage) {
		t.Fatalf("a read with no hash = %v, want ErrInvalidPage", err)
	}
	// A boundary naming no live stream can never be checked: a permanent refusal, not a wait.
	if err := page(`{"position": 100}`, held); !errors.Is(err, historybackfill.ErrInvalidBoundary) {
		t.Fatalf("a boundary with no checkpoint stream = %v, want ErrInvalidBoundary", err)
	}
	// No checkpoint row, no lock against a rewind: wait, even for a block the chain holds.
	var refused *historybackfill.SafeError
	err = page(`{"position": 100, "checkpoint_stream": "live:evm:elsewhere:v1"}`, held)
	if !errors.As(err, &refused) || refused.Code != "history_block_not_canonical" || !refused.BackPressure {
		t.Fatalf("a page fenced on a missing checkpoint = %v, want a history_block_not_canonical wait", err)
	}
}
