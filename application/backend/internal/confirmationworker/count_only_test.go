package confirmationworker

import (
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
)

// Count is the only mode: a snapshot under any other confirms nothing whatever its counts say, and a count confirms
// at exactly its required depth, the inclusion block being the first.
func TestOnlyACountSnapshotConfirms(t *testing.T) {
	t.Parallel()
	inclusion, required := int64(100), int64(6)
	now := time.Now().UTC()
	snapshot := func(mode models.ConfirmationPolicyMode) *models.ChainTransaction {
		return &models.ChainTransaction{
			ConfirmationMode: mode, InclusionPosition: &inclusion, RequiredConfirmationCount: &required,
		}
	}
	checkpoint := checkpointSnapshot{NextPosition: inclusion + required, NodeHeadsObservedAt: now}
	depth := inclusion + required - 1
	for _, mode := range []models.ConfirmationPolicyMode{
		models.ConfirmationPolicyModeSafeTag, models.ConfirmationPolicyModeFinalizedTag,
		models.ConfirmationPolicyModeCommitment, models.ConfirmationPolicyModeValidated,
	} {
		if _, confirmed, err := confirmationUpdates(snapshot(mode), checkpoint, depth, now); confirmed || err == nil ||
			!strings.Contains(err.Error(), "does not own mode") {
			t.Fatalf("a %s snapshot at the count's depth: confirmed %t, %v; want it refused", mode, confirmed, err)
		}
	}
	for _, step := range []struct {
		processed int64
		state     models.ChainTransactionState
	}{
		{depth - 1, models.ChainTransactionStateConfirming},
		{depth, models.ChainTransactionStateConfirmed},
	} {
		updates, confirmed, err := confirmationUpdates(snapshot(models.ConfirmationPolicyModeCount), checkpoint,
			step.processed, now)
		if err != nil || confirmed != (step.state == models.ChainTransactionStateConfirmed) || updates["state"] != step.state {
			t.Fatalf("a count of %d processed through %d: confirmed %t, state %v, %v; want %s",
				required, step.processed, confirmed, updates["state"], err, step.state)
		}
	}
}
