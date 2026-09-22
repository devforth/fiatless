package evmsweep

import (
	"bytes"
	"math/big"
	"reflect"
	"strings"
	"testing"

	"fiatless/internal/models"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/google/uuid"
)

func TestCalculateERC20PlanUsesStrictThresholdAndRetain(t *testing.T) {
	for _, test := range []struct {
		name             string
		ceiling, minimum int64
		retain           int64
		wantOutcome      models.EVMSweepERC20PlanOutcome
		wantAmount       int64
	}{
		{name: "zero", ceiling: 0, minimum: 10, wantOutcome: models.EVMSweepERC20PlanOutcomeZeroBalance},
		{name: "threshold equality", ceiling: 10, minimum: 10, wantOutcome: models.EVMSweepERC20PlanOutcomeBelowThreshold},
		{name: "retain leaves equality", ceiling: 15, minimum: 10, retain: 5, wantOutcome: models.EVMSweepERC20PlanOutcomeBelowThreshold},
		{name: "retain consumes ceiling", ceiling: 5, minimum: 1, retain: 5, wantOutcome: models.EVMSweepERC20PlanOutcomeBelowThreshold},
		{name: "transfer", ceiling: 16, minimum: 10, retain: 5, wantOutcome: models.EVMSweepERC20PlanOutcomeTransfer, wantAmount: 11},
	} {
		t.Run(test.name, func(t *testing.T) {
			outcome, amount := calculateERC20Plan(
				big.NewInt(test.ceiling), big.NewInt(test.minimum), big.NewInt(test.retain),
			)
			if outcome != test.wantOutcome || amount.Cmp(big.NewInt(test.wantAmount)) != 0 {
				t.Fatalf("plan = %s/%s, want %s/%d", outcome, amount, test.wantOutcome, test.wantAmount)
			}
		})
	}
}

func TestERC20TransferCalldataIsExact(t *testing.T) {
	destination := common.HexToAddress("0x1000000000000000000000000000000000000001")
	amount := new(big.Int).SetUint64(0x1234)
	data, err := erc20TransferCalldata(destination, amount)
	if err != nil {
		t.Fatal(err)
	}
	want := make([]byte, 68)
	copy(want[:4], crypto.Keccak256([]byte("transfer(address,uint256)"))[:4])
	copy(want[16:36], destination[:])
	amount.FillBytes(want[36:])
	if !bytes.Equal(data, want) || calldataDigest(data) == calldataDigest(nil) {
		t.Fatalf("ERC-20 calldata = %x", data)
	}
	data[67] = 0
	if amount.Cmp(big.NewInt(0x1234)) != 0 {
		t.Fatal("calldata aliases amount")
	}
	for _, test := range []struct {
		address common.Address
		amount  *big.Int
	}{
		{amount: big.NewInt(1)},
		{address: destination},
		{address: destination, amount: new(big.Int)},
		{address: destination, amount: big.NewInt(-1)},
		{address: destination, amount: new(big.Int).Lsh(big.NewInt(1), 256)},
	} {
		_, err := erc20TransferCalldata(test.address, test.amount)
		if err == nil ||
			!strings.Contains(err.Error(), "invalid EVM ERC-20 transfer calldata") {
			t.Fatalf("calldata input %s/%v: err = %v, want the invalid-input refusal",
				test.address, test.amount, err)
		}
	}
}

func TestERC20PlanIDsAreDeterministicAndKindSeparated(t *testing.T) {
	itemID, observationID := uuid.New(), uuid.New()
	planID := erc20PlanID(itemID, observationID)
	if planID == uuid.Nil || planID != erc20PlanID(itemID, observationID) ||
		planID == erc20PlanID(itemID, uuid.New()) {
		t.Fatalf("deterministic plan ID = %s", planID)
	}
	topUp := erc20PlanLegID(planID, models.EVMSweepERC20PlanLegKindGasTopUp)
	token := erc20PlanLegID(planID, models.EVMSweepERC20PlanLegKindTokenTransfer)
	if topUp == uuid.Nil || token == uuid.Nil || topUp == token ||
		topUp != erc20PlanLegID(planID, models.EVMSweepERC20PlanLegKindGasTopUp) {
		t.Fatalf("deterministic leg IDs = %s/%s", topUp, token)
	}
}

// sameERC20PlanEvidence compares 21 of the 23 plan columns; FeeQuoteStartedAt
// and PlannedAt are database-stamped and compared by samePlanningEvidenceTimes
// on the replay path. A new column must be added to the predicate or excluded
// on purpose here, or a replay silently ignores it.
func TestSameERC20PlanEvidenceCoversEveryColumn(t *testing.T) {
	if fields := reflect.TypeOf(models.EVMSweepERC20Plan{}).NumField(); fields != 23 {
		t.Fatalf("EVMSweepERC20Plan has %d fields; sameERC20PlanEvidence covers 21 + 2 excluded", fields)
	}
}

// sameERC20PlanLeg compares every one of the 21 leg columns. A new column must
// be added to the predicate or excluded on purpose here.
func TestSameERC20PlanLegCoversEveryColumn(t *testing.T) {
	if fields := reflect.TypeOf(models.EVMSweepERC20PlanLeg{}).NumField(); fields != 21 {
		t.Fatalf("EVMSweepERC20PlanLeg has %d fields; sameERC20PlanLeg covers 21", fields)
	}
}
