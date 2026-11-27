package evmsweep

import (
	"context"
	"math/big"
	"strings"
	"testing"

	"fiatless/internal/sweeps"
	"fiatless/internal/tronoutbound"

	"github.com/google/uuid"
)

type stubTronNode struct {
	reference      string
	balance        *big.Int
	prices         TronFeePrices
	referenceBlock tronoutbound.ReferenceBlock
}

func (node stubTronNode) NetworkReference(context.Context) (string, error) {
	return node.reference, nil
}

func (node stubTronNode) AccountBalanceAtHead(context.Context, string) (*big.Int, error) {
	return node.balance, nil
}

func (node stubTronNode) TRC20BalanceAtHead(context.Context, string, string) (*big.Int, error) {
	return node.balance, nil
}

func (node stubTronNode) EstimateEnergyAtHead(
	context.Context, string, string, []byte,
) (tronoutbound.Energy, error) {
	return tronoutbound.Energy{Used: 1}, nil
}

func (node stubTronNode) EnergyFactorAtHead(context.Context, string) (int64, error) {
	return 0, nil
}

func (node stubTronNode) FeePricesAtHead(context.Context) (TronFeePrices, error) {
	return node.prices, nil
}

func (node stubTronNode) ReferenceBlockAtHead(
	context.Context,
) (tronoutbound.ReferenceBlock, error) {
	return node.referenceBlock, nil
}

// A Tron node answers at head, so equality would refuse every newer deposit; only head below confirmed is wrong.
func TestHeadBalanceRuleIsOneSided(t *testing.T) {
	t.Parallel()
	for name, testCase := range map[string]struct {
		head, confirmed *big.Int
		want            bool
	}{
		"head above confirmed is fine": {
			head: big.NewInt(150), confirmed: big.NewInt(100), want: true,
		},
		"head equal to confirmed is fine": {
			head: big.NewInt(100), confirmed: big.NewInt(100), want: true,
		},
		"head below confirmed is refused": {
			head: big.NewInt(99), confirmed: big.NewInt(100), want: false,
		},
		"both zero is fine": {
			head: big.NewInt(0), confirmed: big.NewInt(0), want: true,
		},
		// nil means never projected, not zero; letting them coincide would pass an unprojected item.
		"nil confirmed is refused": {
			head: big.NewInt(100), confirmed: nil, want: false,
		},
		"nil head is refused": {
			head: nil, confirmed: big.NewInt(0), want: false,
		},
		"negative head is refused": {
			head: big.NewInt(-1), confirmed: big.NewInt(0), want: false,
		},
	} {
		if got := sweeps.HeadCovers(testCase.head, testCase.confirmed); got != testCase.want {
			t.Fatalf("%s: consistent = %v, want %v", name, got, testCase.want)
		}
	}
}

// A decimal chain id never matches the genesis-hash reference a Tron node returns.
func TestTronObservationNetworkRejectsAnEVMShapedIdentity(t *testing.T) {
	t.Parallel()
	node := stubTronNode{reference: "0x2b6653dc", balance: big.NewInt(0)}

	valid, err := NewTronObservationNetwork(uuid.New(), "0x2b6653dc", "trongrid", node)
	if err != nil {
		t.Fatalf("a valid Tron network was refused: %v", err)
	}
	if valid.reference != "0x2b6653dc" || valid.provider != "trongrid" {
		t.Fatalf("network fields were not retained: %+v", valid)
	}

	// The refusal must name the reference, proving the shape check fired rather than another guard.
	for name, reference := range map[string]string{
		"EIP-155 chain id": "56",
		"chain code":       "tron-nile",
		"empty":            "",
		"too long":         "0x2b6653dcdd",
		"uppercase hex":    "0x2B6653DC",
	} {
		_, err := NewTronObservationNetwork(uuid.New(), reference, "trongrid", node)
		if err == nil || !strings.Contains(err.Error(), "is not a valid tron runtime reference") {
			t.Fatalf("%s (%q): err = %v, want the reference refusal", name, reference, err)
		}
	}

	// A typed-nil node passes an `== nil` check and panics on first use.
	const badNetwork = "invalid tron sweep observation network"
	var absent TronSweepRPC
	_, err = NewTronObservationNetwork(uuid.New(), "0x2b6653dc", "trongrid", absent)
	if err == nil || !strings.Contains(err.Error(), badNetwork) {
		t.Fatalf("a nil node gave %v, want %q", err, badNetwork)
	}
	_, err = NewTronObservationNetwork(uuid.Nil, "0x2b6653dc", "trongrid", node)
	if err == nil || !strings.Contains(err.Error(), badNetwork) {
		t.Fatalf("a nil blockchain id gave %v, want %q", err, badNetwork)
	}
	_, err = NewTronObservationNetwork(uuid.New(), "0x2b6653dc", "  ", node)
	if err == nil || !strings.Contains(err.Error(), badNetwork) {
		t.Fatalf("a blank provider gave %v, want %q", err, badNetwork)
	}
}

func TestStubTronNodeSatisfiesTheInterface(t *testing.T) {
	t.Parallel()
	var node TronSweepRPC = stubTronNode{}
	if nilInterface(node) {
		t.Fatal("the stub node reads as nil")
	}
}
