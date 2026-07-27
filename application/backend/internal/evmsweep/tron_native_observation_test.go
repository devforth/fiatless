package evmsweep

import (
	"context"

	"fiatless/internal/tronoutbound"
	"math/big"
	"testing"

	"github.com/google/uuid"
)

// stubTronNode is a TronSweepRPC that answers from fields, so the observation
// path's ordering and refusals can be exercised without a node.
type stubTronNode struct {
	reference      string
	balance        *big.Int
	resource       TronAccountResource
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

func (node stubTronNode) AccountResourceAtHead(
	context.Context, string,
) (TronAccountResource, error) {
	return node.resource, nil
}

func (node stubTronNode) EstimateEnergyAtHead(
	context.Context, string, string, []byte,
) (int64, error) {
	return 1, nil
}

func (node stubTronNode) FeePricesAtHead(context.Context) (TronFeePrices, error) {
	return node.prices, nil
}

func (node stubTronNode) ReferenceBlockAtHead(
	context.Context,
) (tronoutbound.ReferenceBlock, error) {
	return node.referenceBlock, nil
}

// TestHeadBalanceRuleIsOneSided is the rule the Tron observation rests on, and it
// is deliberately NOT an equality.
//
// The EVM path can require the node balance and the confirmed balance to agree,
// because both are read at the same block hash. A Tron node serves no historical
// state, so its answer is at HEAD while the confirmed balance is at the confirmed
// block. Requiring equality would fail on every deposit that arrived in between
// — constantly — and the natural next "fix" would be to delete the check.
//
// The direction that must hold is the other one: the head balance can never be
// BELOW the confirmed balance, because the address lane mutex means nothing else
// spends from a deposit address. When it is below, our ledger believes in money
// the chain does not show.
func TestHeadBalanceRuleIsOneSided(t *testing.T) {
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
		// A confirmed balance that was never projected is not the same as zero.
		// Zero is a real balance the ledger can confirm; nil means nobody computed
		// one, and letting those coincide would pass an unprojected item.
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
		if got := tronHeadBalanceIsConsistent(testCase.head, testCase.confirmed); got != testCase.want {
			t.Fatalf("%s: consistent = %v, want %v", name, got, testCase.want)
		}
	}
}

// TestTronObservationNetworkRejectsAnEVMShapedIdentity proves the constructor
// will not accept a chain id where a reference belongs.
//
// The two are both "the network's id" in casual speech and are not
// interchangeable: a decimal chain id passed here would be compared against the
// genesis-hash prefix a Tron node returns, never match, and the lane would refuse
// every item with a node-identity error while the real fault was configuration.
func TestTronObservationNetworkRejectsAnEVMShapedIdentity(t *testing.T) {
	node := stubTronNode{reference: "0x2b6653dc", balance: big.NewInt(0)}

	valid, err := NewTronObservationNetwork(uuid.New(), "0x2b6653dc", "trongrid", node)
	if err != nil {
		t.Fatalf("a valid Tron network was refused: %v", err)
	}
	if valid.reference != "0x2b6653dc" || valid.provider != "trongrid" {
		t.Fatalf("network fields were not retained: %+v", valid)
	}

	for name, reference := range map[string]string{
		"EIP-155 chain id": "56",
		"chain code":       "tron-nile",
		"empty":            "",
		"too long":         "0x2b6653dcdd",
		"uppercase hex":    "0x2B6653DC",
	} {
		if _, err := NewTronObservationNetwork(
			uuid.New(), reference, "trongrid", node,
		); err == nil {
			t.Fatalf("%s (%q) was accepted as a Tron reference", name, reference)
		}
	}

	// A typed-nil node passes an `== nil` check and then panics on first use, which
	// is why every constructor here screens through nilInterface.
	var absent TronSweepRPC
	if _, err := NewTronObservationNetwork(
		uuid.New(), "0x2b6653dc", "trongrid", absent,
	); err == nil {
		t.Fatal("a nil node was accepted")
	}
	if _, err := NewTronObservationNetwork(
		uuid.Nil, "0x2b6653dc", "trongrid", node,
	); err == nil {
		t.Fatal("a nil blockchain id was accepted")
	}
	if _, err := NewTronObservationNetwork(
		uuid.New(), "0x2b6653dc", "  ", node,
	); err == nil {
		t.Fatal("a blank provider was accepted")
	}
}

// TestStubTronNodeSatisfiesTheInterface is a compile-time assertion in test form.
// It exists so that widening TronSweepRPC breaks here — where the fix is to
// implement the new method — rather than in the middle of a fixture.
func TestStubTronNodeSatisfiesTheInterface(t *testing.T) {
	var node TronSweepRPC = stubTronNode{}
	if nilInterface(node) {
		t.Fatal("the stub node reads as nil")
	}
}
