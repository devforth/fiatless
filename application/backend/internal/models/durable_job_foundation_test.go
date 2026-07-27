package models

import "testing"

func TestDurableJobFoundationEnums(t *testing.T) {
	t.Parallel()

	for _, status := range []ProjectStatus{ProjectStatusActive, ProjectStatusSuspended} {
		if !status.Valid() {
			t.Fatalf("supported project status %q reported invalid", status)
		}
	}
	if ProjectStatus("invalid").Valid() {
		t.Fatal("invalid project status reported valid")
	}

	for _, scope := range []APIScope{
		APIScopeWalletsWrite,
		APIScopeLedgerRead,
		APIScopeWithdrawalsWrite,
		APIScopeWebhooksManage,
		APIScopeAdminSweep,
		APIScopeAdminChains,
		APIScopeAdminAssets,
	} {
		if !scope.Valid() {
			t.Fatalf("supported API scope %q reported invalid", scope)
		}
	}
	if APIScope("root").Valid() {
		t.Fatal("unknown API scope reported valid")
	}

	for _, status := range []IdempotencyStatus{
		IdempotencyStatusProcessing,
		IdempotencyStatusCompleted,
		IdempotencyStatusFailed,
	} {
		if !status.Valid() {
			t.Fatalf("supported idempotency status %q reported invalid", status)
		}
	}
	if IdempotencyStatusProcessing.Terminal() {
		t.Fatal("processing idempotency claim reported terminal")
	}
	if !IdempotencyStatusCompleted.Terminal() || !IdempotencyStatusFailed.Terminal() {
		t.Fatal("terminal idempotency status reported non-terminal")
	}
	if IdempotencyStatus("invalid").Valid() || IdempotencyStatus("invalid").Terminal() {
		t.Fatal("invalid idempotency status accepted")
	}

	historyStatuses := []HistoryBackfillJobStatus{
		HistoryBackfillJobStatusPending,
		HistoryBackfillJobStatusRunning,
		HistoryBackfillJobStatusRetry,
		HistoryBackfillJobStatusCompleted,
		HistoryBackfillJobStatusFailed,
		HistoryBackfillJobStatusDead,
		HistoryBackfillJobStatusCancelled,
	}
	for _, status := range historyStatuses {
		if !status.Valid() {
			t.Fatalf("supported history status %q reported invalid", status)
		}
	}
	if HistoryBackfillJobStatusPending.Terminal() || HistoryBackfillJobStatusRunning.Terminal() || HistoryBackfillJobStatusRetry.Terminal() {
		t.Fatal("runnable history status reported terminal")
	}
	for _, status := range []HistoryBackfillJobStatus{
		HistoryBackfillJobStatusCompleted,
		HistoryBackfillJobStatusFailed,
		HistoryBackfillJobStatusDead,
		HistoryBackfillJobStatusCancelled,
	} {
		if !status.Terminal() {
			t.Fatalf("terminal history status %q reported non-terminal", status)
		}
	}
	if HistoryBackfillJobStatus("invalid").Valid() || HistoryBackfillJobStatus("invalid").Terminal() {
		t.Fatal("invalid history status accepted")
	}

	for _, phase := range []AssetActivationPhase{
		AssetActivationPhaseBoundary,
		AssetActivationPhaseCoverage,
		AssetActivationPhaseLiveHandoff,
		AssetActivationPhaseComplete,
	} {
		if !phase.Valid() {
			t.Fatalf("supported activation phase %q reported invalid", phase)
		}
	}
	if AssetActivationPhase("invalid").Valid() {
		t.Fatal("invalid activation phase reported valid")
	}

	activationStatuses := []AssetActivationJobStatus{
		AssetActivationJobStatusPending,
		AssetActivationJobStatusRunning,
		AssetActivationJobStatusRetry,
		AssetActivationJobStatusActive,
		AssetActivationJobStatusFailed,
		AssetActivationJobStatusDead,
		AssetActivationJobStatusCancelled,
	}
	for _, status := range activationStatuses {
		if !status.Valid() {
			t.Fatalf("supported activation status %q reported invalid", status)
		}
	}
	if AssetActivationJobStatusPending.Terminal() || AssetActivationJobStatusRunning.Terminal() || AssetActivationJobStatusRetry.Terminal() {
		t.Fatal("runnable activation status reported terminal")
	}
	for _, status := range []AssetActivationJobStatus{
		AssetActivationJobStatusActive,
		AssetActivationJobStatusFailed,
		AssetActivationJobStatusDead,
		AssetActivationJobStatusCancelled,
	} {
		if !status.Terminal() {
			t.Fatalf("terminal activation status %q reported non-terminal", status)
		}
	}
	if AssetActivationJobStatus("invalid").Valid() || AssetActivationJobStatus("invalid").Terminal() {
		t.Fatal("invalid activation status accepted")
	}

	for _, actor := range []AuditActorType{
		AuditActorTypeAPIKey,
		AuditActorTypeAdminUser,
		AuditActorTypeSystem,
		AuditActorTypeWorker,
	} {
		if !actor.Valid() {
			t.Fatalf("supported audit actor type %q reported invalid", actor)
		}
	}
	if AuditActorType("invalid").Valid() {
		t.Fatal("invalid audit actor type reported valid")
	}
}
