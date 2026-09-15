package evmsweep

import (
	"math/big"
	"reflect"
	"testing"

	"fiatless/internal/models"
)

func TestCalculateNativePlanUsesStrictThresholdWithoutUnderflow(t *testing.T) {
	tests := []struct {
		name        string
		ceiling     string
		minimum     string
		retain      string
		maximumFee  string
		wantOutcome models.EVMSweepNativePlanOutcome
		wantAmount  string
	}{
		{"zero ceiling", "0", "1", "0", "", models.EVMSweepNativePlanOutcomeZeroBalance, "0"},
		{"retain equals ceiling", "10", "1", "10", "", models.EVMSweepNativePlanOutcomeBelowThreshold, "0"},
		{"retain exceeds ceiling", "10", "1", "11", "", models.EVMSweepNativePlanOutcomeBelowThreshold, "0"},
		{"fee equals remainder", "10", "1", "2", "8", models.EVMSweepNativePlanOutcomeBelowThreshold, "0"},
		{"fee exceeds remainder", "10", "1", "2", "9", models.EVMSweepNativePlanOutcomeBelowThreshold, "0"},
		{"amount equals minimum", "10", "3", "2", "5", models.EVMSweepNativePlanOutcomeBelowThreshold, "0"},
		{"one atomic above minimum", "11", "3", "2", "5", models.EVMSweepNativePlanOutcomeTransfer, "4"},
		{
			"uint256 maximum", maxEVMUint256.String(), "3", "1", "2",
			models.EVMSweepNativePlanOutcomeTransfer,
			new(big.Int).Sub(new(big.Int).Set(maxEVMUint256), big.NewInt(3)).String(),
		},
	}
	for _, testCase := range tests {
		t.Run(testCase.name, func(t *testing.T) {
			ceiling := mustPlanBigInt(t, testCase.ceiling)
			minimum := mustPlanBigInt(t, testCase.minimum)
			retain := mustPlanBigInt(t, testCase.retain)
			var fee *big.Int
			if testCase.maximumFee != "" {
				fee = mustPlanBigInt(t, testCase.maximumFee)
			}
			outcome, amount := calculateNativePlan(ceiling, minimum, retain, fee)
			if outcome != testCase.wantOutcome || amount.String() != testCase.wantAmount {
				t.Fatalf("native plan = %s/%s, want %s/%s",
					outcome, amount, testCase.wantOutcome, testCase.wantAmount)
			}
		})
	}
}

func mustPlanBigInt(t *testing.T, raw string) *big.Int {
	t.Helper()
	value, ok := new(big.Int).SetString(raw, 10)
	if !ok {
		t.Fatalf("parse plan integer %q", raw)
	}
	return value
}

var maxEVMUint256 = new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 256), big.NewInt(1))

// sameNativePlanEvidence compares 27 of the 29 columns; FeeQuoteStartedAt and
// PlannedAt are database-stamped and compared by samePlanningEvidenceTimes on
// the replay path. A new column must be added to the predicate or excluded on
// purpose here, or a replay silently ignores it.
func TestSameNativePlanEvidenceCoversEveryColumn(t *testing.T) {
	if fields := reflect.TypeOf(models.EVMSweepNativePlan{}).NumField(); fields != 29 {
		t.Fatalf("EVMSweepNativePlan has %d fields; sameNativePlanEvidence covers 27 + 2 excluded", fields)
	}
}
