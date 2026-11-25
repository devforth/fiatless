package confirmations

import (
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
