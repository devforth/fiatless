package confirmations

import (
	"encoding/json"
	"errors"
	"math"
	"testing"
	"time"
)

func TestCalculateCountTronFiveOfNineteen(t *testing.T) {
	inclusion := uint64(67_123_450)
	head := inclusion + 4
	calculatedAt := time.Date(2026, time.July, 11, 12, 0, 0, 0, time.UTC)

	got, err := CalculateCount(CountInput{
		InclusionPosition: &inclusion,
		ProcessedPosition: &head,
		Required:          19,
		Metadata: Metadata{
			PolicyID:      "tron-mainnet-standard",
			PolicyVersion: 3,
			CalculatedAt:  calculatedAt,
		},
	})
	if err != nil {
		t.Fatalf("CalculateCount() error = %v", err)
	}

	assertUint64Pointer(t, "current", got.Current, 5)
	assertUint64Pointer(t, "required", got.Required, 19)
	assertUint64Pointer(t, "remaining", got.Remaining, 14)
	assertUint8Pointer(t, "progress", got.ProgressPercent, 26)
	assertUint64Pointer(t, "required position", got.RequiredPosition, inclusion+18)
	if got.State != StateConfirming {
		t.Fatalf("state = %q, want %q", got.State, StateConfirming)
	}
	if got.Mode != ModeCount {
		t.Fatalf("mode = %q, want %q", got.Mode, ModeCount)
	}
	if got.PolicyID != "tron-mainnet-standard" || got.PolicyVersion != 3 {
		t.Fatalf("policy = %q/%d, want tron-mainnet-standard/3", got.PolicyID, got.PolicyVersion)
	}
	if !got.CalculatedAt.Equal(calculatedAt) {
		t.Fatalf("calculated_at = %v, want %v", got.CalculatedAt, calculatedAt)
	}
}

func TestCalculateCountInclusionCountsAsOne(t *testing.T) {
	inclusion := uint64(100)
	head := inclusion

	got, err := CalculateCount(CountInput{
		InclusionPosition: &inclusion,
		ProcessedPosition: &head,
		Required:          19,
	})
	if err != nil {
		t.Fatalf("CalculateCount() error = %v", err)
	}

	assertUint64Pointer(t, "current", got.Current, 1)
	assertUint64Pointer(t, "remaining", got.Remaining, 18)
	assertUint8Pointer(t, "progress", got.ProgressPercent, 5)
	if got.State != StateConfirming {
		t.Fatalf("state = %q, want %q", got.State, StateConfirming)
	}
}

func TestCalculateCountBeforeInclusion(t *testing.T) {
	head := uint64(99)

	got, err := CalculateCount(CountInput{
		ProcessedPosition: &head,
		Required:          19,
	})
	if err != nil {
		t.Fatalf("CalculateCount() error = %v", err)
	}

	assertUint64Pointer(t, "current", got.Current, 0)
	assertUint64Pointer(t, "remaining", got.Remaining, 19)
	assertUint8Pointer(t, "progress", got.ProgressPercent, 0)
	if got.RequiredPosition != nil {
		t.Fatalf("required position = %d, want nil", *got.RequiredPosition)
	}
	if got.State != StateDetected {
		t.Fatalf("state = %q, want %q", got.State, StateDetected)
	}
}

func TestCalculateCountHeadBeforeInclusion(t *testing.T) {
	inclusion := uint64(100)
	head := uint64(99)

	got, err := CalculateCount(CountInput{
		InclusionPosition: &inclusion,
		ProcessedPosition: &head,
		Required:          19,
	})
	if err != nil {
		t.Fatalf("CalculateCount() error = %v", err)
	}

	assertUint64Pointer(t, "current", got.Current, 0)
	assertUint64Pointer(t, "remaining", got.Remaining, 19)
	assertUint64Pointer(t, "required position", got.RequiredPosition, 118)
	if got.State != StateDetected {
		t.Fatalf("state = %q, want %q", got.State, StateDetected)
	}
}

func TestCalculateCountThresholdAndCap(t *testing.T) {
	tests := []struct {
		name      string
		head      uint64
		current   uint64
		remaining uint64
		progress  uint8
		wantState State
	}{
		{name: "one before threshold", head: 117, current: 18, remaining: 1, progress: 94, wantState: StateConfirming},
		{name: "at threshold", head: 118, current: 19, remaining: 0, progress: 100, wantState: StateConfirmed},
		{name: "beyond threshold", head: 119, current: 20, remaining: 0, progress: 100, wantState: StateConfirmed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			inclusion := uint64(100)
			got, err := CalculateCount(CountInput{
				InclusionPosition: &inclusion,
				ProcessedPosition: &tt.head,
				Required:          19,
			})
			if err != nil {
				t.Fatalf("CalculateCount() error = %v", err)
			}
			assertUint64Pointer(t, "current", got.Current, tt.current)
			assertUint64Pointer(t, "remaining", got.Remaining, tt.remaining)
			assertUint8Pointer(t, "progress", got.ProgressPercent, tt.progress)
			if got.State != tt.wantState {
				t.Fatalf("state = %q, want %q", got.State, tt.wantState)
			}
		})
	}
}

func TestCalculateCountRevertedResetsProgress(t *testing.T) {
	inclusion := uint64(100)
	head := uint64(110)

	got, err := CalculateCount(CountInput{
		InclusionPosition: &inclusion,
		ProcessedPosition: &head,
		Required:          19,
		Reverted:          true,
	})
	if err != nil {
		t.Fatalf("CalculateCount() error = %v", err)
	}

	if got.State != StateReverted {
		t.Fatalf("state = %q, want %q", got.State, StateReverted)
	}
	assertUint64Pointer(t, "current", got.Current, 0)
	assertUint64Pointer(t, "remaining", got.Remaining, 19)
	assertUint8Pointer(t, "progress", got.ProgressPercent, 0)
	if got.InclusionPosition != nil || got.RequiredPosition != nil {
		t.Fatalf("reverted canonical positions = %v/%v, want nil/nil", got.InclusionPosition, got.RequiredPosition)
	}
}

func TestCalculateCountRejectsInvalidRequiredAndOverflows(t *testing.T) {
	t.Run("zero required", func(t *testing.T) {
		_, err := CalculateCount(CountInput{Required: 0})
		if !errors.Is(err, ErrRequiredConfirmations) {
			t.Fatalf("error = %v, want %v", err, ErrRequiredConfirmations)
		}
	})

	t.Run("required position", func(t *testing.T) {
		inclusion := uint64(math.MaxUint64 - 1)
		_, err := CalculateCount(CountInput{InclusionPosition: &inclusion, Required: 3})
		if !errors.Is(err, ErrPositionOverflow) {
			t.Fatalf("error = %v, want %v", err, ErrPositionOverflow)
		}
	})

	t.Run("current count", func(t *testing.T) {
		inclusion := uint64(0)
		head := uint64(math.MaxUint64)
		_, err := CalculateCount(CountInput{
			InclusionPosition: &inclusion,
			ProcessedPosition: &head,
			Required:          1,
		})
		if !errors.Is(err, ErrConfirmationOverflow) {
			t.Fatalf("error = %v, want %v", err, ErrConfirmationOverflow)
		}
	})
}

func TestCalculateCountProgressIsOverflowSafe(t *testing.T) {
	inclusion := uint64(1)
	head := uint64(math.MaxUint64 - 1)

	got, err := CalculateCount(CountInput{
		InclusionPosition: &inclusion,
		ProcessedPosition: &head,
		Required:          math.MaxUint64,
	})
	if err != nil {
		t.Fatalf("CalculateCount() error = %v", err)
	}

	assertUint64Pointer(t, "current", got.Current, math.MaxUint64-1)
	assertUint64Pointer(t, "remaining", got.Remaining, 1)
	assertUint8Pointer(t, "progress", got.ProgressPercent, 99)
	assertUint64Pointer(t, "required position", got.RequiredPosition, math.MaxUint64)
}

func TestCalculateCountCarriesScannerFreshness(t *testing.T) {
	calculatedAt := time.Date(2026, time.July, 11, 18, 45, 30, 0, time.FixedZone("EEST", 3*60*60))
	lag := uint64(27)
	inputLag := lag

	got, err := CalculateCount(CountInput{
		Required: 19,
		Metadata: Metadata{
			CalculatedAt: calculatedAt,
			ScannerStale: true,
			ScannerLag:   &inputLag,
		},
	})
	if err != nil {
		t.Fatalf("CalculateCount() error = %v", err)
	}

	if !got.ScannerStale {
		t.Fatal("scanner_stale = false, want true")
	}
	assertUint64Pointer(t, "scanner lag", got.ScannerLag, lag)
	if !got.CalculatedAt.Equal(calculatedAt) {
		t.Fatalf("calculated_at = %v, want %v", got.CalculatedAt, calculatedAt)
	}

	inputLag = 0
	assertUint64Pointer(t, "cloned scanner lag", got.ScannerLag, lag)
}

func TestCalculatePhaseSolanaCommitment(t *testing.T) {
	tests := []struct {
		name    string
		current Phase
		target  Phase
		state   State
	}{
		{name: "pending", current: PhasePending, target: PhaseFinalized, state: StateDetected},
		{name: "processed", current: PhaseProcessed, target: PhaseFinalized, state: StateConfirming},
		{name: "confirmed", current: PhaseConfirmed, target: PhaseFinalized, state: StateConfirming},
		{name: "finalized", current: PhaseFinalized, target: PhaseFinalized, state: StateConfirmed},
		{name: "configured confirmed target", current: PhaseFinalized, target: PhaseConfirmed, state: StateConfirmed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CalculatePhase(PhaseInput{
				Mode:         ModeCommitment,
				CurrentPhase: tt.current,
				TargetPhase:  tt.target,
			})
			if err != nil {
				t.Fatalf("CalculatePhase() error = %v", err)
			}
			if got.State != tt.state {
				t.Fatalf("state = %q, want %q", got.State, tt.state)
			}
			assertPhaseOnly(t, got, tt.current, tt.target)
		})
	}
}

func TestCalculatePhaseXRPLValidation(t *testing.T) {
	tests := []struct {
		name    string
		current Phase
		state   State
	}{
		{name: "pending validation", current: PhasePendingValidation, state: StateDetected},
		{name: "validated", current: PhaseValidated, state: StateConfirmed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CalculatePhase(PhaseInput{
				Mode:         ModeValidated,
				CurrentPhase: tt.current,
				TargetPhase:  PhaseValidated,
			})
			if err != nil {
				t.Fatalf("CalculatePhase() error = %v", err)
			}
			if got.State != tt.state {
				t.Fatalf("state = %q, want %q", got.State, tt.state)
			}
			assertPhaseOnly(t, got, tt.current, PhaseValidated)
		})
	}
}

func TestCalculatePhaseEVMTagModes(t *testing.T) {
	tests := []struct {
		name    string
		mode    Mode
		current Phase
		target  Phase
		state   State
	}{
		{name: "safe included", mode: ModeSafeTag, current: PhaseIncluded, target: PhaseSafe, state: StateConfirming},
		{name: "safe reached", mode: ModeSafeTag, current: PhaseSafe, target: PhaseSafe, state: StateConfirmed},
		{name: "safe exceeded", mode: ModeSafeTag, current: PhaseFinalized, target: PhaseSafe, state: StateConfirmed},
		{name: "finalized at safe", mode: ModeFinalizedTag, current: PhaseSafe, target: PhaseFinalized, state: StateConfirming},
		{name: "finalized reached", mode: ModeFinalizedTag, current: PhaseFinalized, target: PhaseFinalized, state: StateConfirmed},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := CalculatePhase(PhaseInput{
				Mode:         tt.mode,
				CurrentPhase: tt.current,
				TargetPhase:  tt.target,
			})
			if err != nil {
				t.Fatalf("CalculatePhase() error = %v", err)
			}
			if got.State != tt.state {
				t.Fatalf("state = %q, want %q", got.State, tt.state)
			}
			assertPhaseOnly(t, got, tt.current, tt.target)
		})
	}
}

func TestCalculatePhaseRevertedAndStale(t *testing.T) {
	calculatedAt := time.Date(2026, time.July, 11, 12, 0, 0, 0, time.UTC)
	lag := uint64(10)
	inclusion := uint64(42)

	got, err := CalculatePhase(PhaseInput{
		Mode:              ModeCommitment,
		CurrentPhase:      PhaseConfirmed,
		TargetPhase:       PhaseFinalized,
		InclusionPosition: &inclusion,
		Reverted:          true,
		Metadata: Metadata{
			CalculatedAt: calculatedAt,
			ScannerStale: true,
			ScannerLag:   &lag,
		},
	})
	if err != nil {
		t.Fatalf("CalculatePhase() error = %v", err)
	}

	if got.State != StateReverted {
		t.Fatalf("state = %q, want %q", got.State, StateReverted)
	}
	if got.InclusionPosition != nil {
		t.Fatalf("reverted canonical inclusion = %d, want nil", *got.InclusionPosition)
	}
	if !got.ScannerStale || !got.CalculatedAt.Equal(calculatedAt) {
		t.Fatalf("freshness = stale:%v calculated:%v", got.ScannerStale, got.CalculatedAt)
	}
	assertUint64Pointer(t, "scanner lag", got.ScannerLag, 10)
	assertPhaseOnly(t, got, PhaseConfirmed, PhaseFinalized)
}

func TestCalculatePhaseRejectsInvalidCombinations(t *testing.T) {
	tests := []struct {
		name  string
		input PhaseInput
		want  error
	}{
		{
			name:  "count is not a phase mode",
			input: PhaseInput{Mode: ModeCount, CurrentPhase: PhaseIncluded, TargetPhase: PhaseSafe},
			want:  ErrInvalidMode,
		},
		{
			name:  "safe tag has fixed target",
			input: PhaseInput{Mode: ModeSafeTag, CurrentPhase: PhaseIncluded, TargetPhase: PhaseFinalized},
			want:  ErrInvalidTargetPhase,
		},
		{
			name:  "finalized tag has fixed target",
			input: PhaseInput{Mode: ModeFinalizedTag, CurrentPhase: PhaseSafe, TargetPhase: PhaseSafe},
			want:  ErrInvalidTargetPhase,
		},
		{
			name:  "commitment cannot target pending",
			input: PhaseInput{Mode: ModeCommitment, CurrentPhase: PhasePending, TargetPhase: PhasePending},
			want:  ErrInvalidTargetPhase,
		},
		{
			name:  "commitment rejects XRPL phase",
			input: PhaseInput{Mode: ModeCommitment, CurrentPhase: PhaseValidated, TargetPhase: PhaseFinalized},
			want:  ErrInvalidPhase,
		},
		{
			name:  "validated has fixed target",
			input: PhaseInput{Mode: ModeValidated, CurrentPhase: PhasePendingValidation, TargetPhase: PhaseConfirmed},
			want:  ErrInvalidTargetPhase,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := CalculatePhase(tt.input)
			if !errors.Is(err, tt.want) {
				t.Fatalf("error = %v, want %v", err, tt.want)
			}
		})
	}
}

func TestReadModelJSONUsesNullForPhaseCounts(t *testing.T) {
	got, err := CalculatePhase(PhaseInput{
		Mode:         ModeValidated,
		CurrentPhase: PhasePendingValidation,
		TargetPhase:  PhaseValidated,
	})
	if err != nil {
		t.Fatalf("CalculatePhase() error = %v", err)
	}

	encoded, err := json.Marshal(got)
	if err != nil {
		t.Fatalf("json.Marshal() error = %v", err)
	}

	var document map[string]any
	if err := json.Unmarshal(encoded, &document); err != nil {
		t.Fatalf("json.Unmarshal() error = %v", err)
	}
	for _, field := range []string{"current", "required", "remaining", "progress_percent", "required_position"} {
		value, exists := document[field]
		if !exists {
			t.Fatalf("JSON field %q is absent; want explicit null", field)
		}
		if value != nil {
			t.Fatalf("JSON field %q = %v, want null", field, value)
		}
	}
	if document["current_phase"] != string(PhasePendingValidation) {
		t.Fatalf("current_phase = %v, want %q", document["current_phase"], PhasePendingValidation)
	}
	if document["target_phase"] != string(PhaseValidated) {
		t.Fatalf("target_phase = %v, want %q", document["target_phase"], PhaseValidated)
	}
}

func assertPhaseOnly(t *testing.T, got ReadModel, current, target Phase) {
	t.Helper()
	if got.Current != nil || got.Required != nil || got.Remaining != nil || got.ProgressPercent != nil || got.RequiredPosition != nil {
		t.Fatalf("phase numeric fields = current:%v required:%v remaining:%v progress:%v required_position:%v; want all nil", got.Current, got.Required, got.Remaining, got.ProgressPercent, got.RequiredPosition)
	}
	if got.CurrentPhase == nil || *got.CurrentPhase != current {
		t.Fatalf("current phase = %v, want %q", got.CurrentPhase, current)
	}
	if got.TargetPhase == nil || *got.TargetPhase != target {
		t.Fatalf("target phase = %v, want %q", got.TargetPhase, target)
	}
}

func assertUint64Pointer(t *testing.T, name string, got *uint64, want uint64) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = nil, want %d", name, want)
	}
	if *got != want {
		t.Fatalf("%s = %d, want %d", name, *got, want)
	}
}

func assertUint8Pointer(t *testing.T, name string, got *uint8, want uint8) {
	t.Helper()
	if got == nil {
		t.Fatalf("%s = nil, want %d", name, want)
	}
	if *got != want {
		t.Fatalf("%s = %d, want %d", name, *got, want)
	}
}
