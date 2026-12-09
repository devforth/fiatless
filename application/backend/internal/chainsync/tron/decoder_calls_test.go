package tron

import (
	"errors"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/models"
)

func TestDecodeCallValueIsANativeTransferToTheContract(t *testing.T) {
	decoder, nativeID, _ := testDecoder(t)
	contract := usdtContract
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(40), BlockHash: testTxHash(41), BlockNumber: 800,
		ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &contract,
		ValueSun: "100000000", FeeSun: "8689380", Succeeded: true,
	})
	if err != nil {
		t.Fatalf("decode a payable call: %v", err)
	}
	if len(decoded.Events) != 2 {
		t.Fatalf("events = %d, want the transfer and the fee: %#v", len(decoded.Events), decoded.Events)
	}
	transfer := decoded.Events[0]
	if transfer.EventKind != EventKindNativeTransfer ||
		transfer.EventKey != "tron:"+normalizedTestTxHash(t, 40)+":native:root" {
		t.Fatalf("call_value event = %#v", transfer)
	}
	if len(transfer.Effects) != 2 {
		t.Fatalf("call_value effects = %#v", transfer.Effects)
	}
	debit, credit := transfer.Effects[0], transfer.Effects[1]
	if debit.Address != senderBase58 || debit.RawAmount != "-100000000" || debit.Amount.String() != "-100" ||
		debit.Kind != models.ChainEffectKindBalanceDelta || debit.ChainAssetID != nativeID {
		t.Fatalf("caller debit = %#v", debit)
	}
	if credit.Address != contract || credit.RawAmount != "100000000" || credit.Amount.String() != "100" {
		t.Fatalf("contract credit = %#v", credit)
	}
	if decoded.Events[1].EventKind != EventKindTransactionFee {
		t.Fatalf("second event = %#v, want the fee", decoded.Events[1])
	}
}

func TestDecodeRevertedCallValueChargesOnlyFee(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	contract := usdtContract
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(42), BlockHash: testTxHash(43), BlockNumber: 801,
		ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &contract,
		ValueSun: "40000000", FeeSun: "1234", Succeeded: false,
	})
	if err != nil {
		t.Fatalf("decode a reverted payable call: %v", err)
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindTransactionFee {
		t.Fatalf("reverted call events = %#v, want only the fee", decoded.Events)
	}
}

func TestDecodeInternalTransfersPostBothLegs(t *testing.T) {
	decoder, nativeID, _ := testDecoder(t)
	contract, third := usdtContract, otherToken
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(44), BlockHash: testTxHash(45), BlockNumber: 802,
		ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &contract,
		ValueSun: "0", FeeSun: "0", Succeeded: true,
		InternalTransfers: []InternalTransfer{
			{Index: 0, From: contract, To: senderBase58, ValueSun: "1000000"},
			{Index: 3, From: contract, To: third, ValueSun: "250"},
		},
	})
	if err != nil {
		t.Fatalf("decode internal transfers: %v", err)
	}
	if len(decoded.Events) != 2 {
		t.Fatalf("events = %#v, want two internal transfers and no fee", decoded.Events)
	}
	hash := normalizedTestTxHash(t, 44)
	refund := decoded.Events[0]
	if refund.EventKind != EventKindNativeTransfer || refund.EventKey != "tron:"+hash+":native:internal:0" {
		t.Fatalf("refund event = %#v", refund)
	}
	if len(refund.Effects) != 2 || refund.Effects[0].Address != contract || refund.Effects[0].RawAmount != "-1000000" ||
		refund.Effects[1].Address != senderBase58 || refund.Effects[1].RawAmount != "1000000" ||
		refund.Effects[1].ChainAssetID != nativeID || refund.Effects[1].Kind != models.ChainEffectKindBalanceDelta {
		t.Fatalf("refund effects = %#v", refund.Effects)
	}
	if decoded.Events[1].EventKey != "tron:"+hash+":native:internal:3" {
		t.Fatalf("second internal event key = %q", decoded.Events[1].EventKey)
	}
}

func TestDecodeInternalTransfersSkipWhatMovesNothing(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	contract := usdtContract
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(46), BlockHash: testTxHash(47), BlockNumber: 803,
		ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &contract,
		ValueSun: "0", FeeSun: "0", Succeeded: true,
		InternalTransfers: []InternalTransfer{
			{Index: 0, From: contract, To: senderBase58, ValueSun: "0"},
			{Index: 1, From: contract, To: contract, ValueSun: "500"},
		},
	})
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if len(decoded.Events) != 0 {
		t.Fatalf("events = %#v, want none", decoded.Events)
	}
}

func TestDecodeInternalTransfersRefuseTheWrongShape(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	contract, recipient := usdtContract, payeeBase58
	leg := InternalTransfer{Index: 0, From: contract, To: senderBase58, ValueSun: "5"}
	for _, test := range []struct {
		name        string
		observation Observation
	}{
		{"internal transfer on a reverted call", Observation{
			TxHash: testTxHash(50), BlockHash: testTxHash(51), BlockNumber: 804,
			ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &contract,
			FeeSun: "1", Succeeded: false, InternalTransfers: []InternalTransfer{leg},
		}},
		{"internal transfer on a plain transfer", Observation{
			TxHash: testTxHash(52), BlockHash: testTxHash(53), BlockNumber: 805,
			ContractType: ContractTypeTransfer, From: senderBase58, To: &recipient,
			ValueSun: "10", FeeSun: "1", Succeeded: true, InternalTransfers: []InternalTransfer{leg},
		}},
		{"duplicate position", Observation{
			TxHash: testTxHash(54), BlockHash: testTxHash(55), BlockNumber: 806,
			ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &contract,
			FeeSun: "1", Succeeded: true, InternalTransfers: []InternalTransfer{leg, leg},
		}},
		{"zero-address sender", Observation{
			TxHash: testTxHash(56), BlockHash: testTxHash(57), BlockNumber: 807,
			ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &contract,
			FeeSun: "1", Succeeded: true,
			InternalTransfers: []InternalTransfer{{Index: 0, From: ZeroAddress, To: senderBase58, ValueSun: "5"}},
		}},
		{"signed value", Observation{
			TxHash: testTxHash(58), BlockHash: testTxHash(59), BlockNumber: 808,
			ContractType: ContractTypeTriggerSmart, From: senderBase58, To: &contract,
			FeeSun: "1", Succeeded: true,
			InternalTransfers: []InternalTransfer{{Index: 0, From: contract, To: senderBase58, ValueSun: "-5"}},
		}},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := decoder.Decode(test.observation)
			if err == nil {
				t.Fatal("decoder accepted a malformed internal transfer")
			}
			if !errors.Is(err, ErrInvalidObservation) {
				t.Fatalf("error = %v, want ErrInvalidObservation", err)
			}
		})
	}
}

func TestDecodeADeployPaysLikeACall(t *testing.T) {
	decoder, nativeID, _ := testDecoder(t)
	contract := otherToken
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(60), BlockHash: testTxHash(61), BlockNumber: 810,
		ContractType: ContractTypeCreateSmart, From: senderBase58, To: &contract,
		ValueSun: "3000000", FeeSun: "1234000", Succeeded: true,
		InternalTransfers: []InternalTransfer{{Index: 0, From: contract, To: payeeBase58, ValueSun: "2500000"}},
	})
	if err != nil {
		t.Fatalf("decode a paid deploy: %v", err)
	}
	hash := normalizedTestTxHash(t, 60)
	if len(decoded.Events) != 3 ||
		decoded.Events[0].EventKey != "tron:"+hash+":native:root" ||
		decoded.Events[1].EventKey != "tron:"+hash+":native:internal:0" ||
		decoded.Events[2].EventKind != EventKindTransactionFee {
		t.Fatalf("deploy events = %#v, want the funding, the constructor's payment and the fee", decoded.Events)
	}
	funding, payment := decoded.Events[0].Effects, decoded.Events[1].Effects
	if len(funding) != 2 || funding[0].Address != senderBase58 || funding[0].RawAmount != "-3000000" ||
		funding[1].Address != contract || funding[1].RawAmount != "3000000" {
		t.Fatalf("funding effects = %#v", funding)
	}
	if len(payment) != 2 || payment[1].Address != payeeBase58 || payment[1].RawAmount != "2500000" ||
		payment[1].ChainAssetID != nativeID {
		t.Fatalf("constructor payment effects = %#v", payment)
	}
}

func TestDecodeRefusesAPaidDeployWithNoContract(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	_, err := decoder.Decode(Observation{
		TxHash: testTxHash(62), BlockHash: testTxHash(63), BlockNumber: 811,
		ContractType: ContractTypeCreateSmart, From: senderBase58,
		ValueSun: "3000000", FeeSun: "1", Succeeded: true,
	})
	if !errors.Is(err, ErrInvalidObservation) || !strings.Contains(err.Error(), "has no recipient") {
		t.Fatalf("paid deploy without a contract: %v", err)
	}
}

// The source names no contract for a reverted deploy; anyone can send one, so it must not wedge the chain.
func TestDecodeARevertedPaidDeployChargesOnlyTheFee(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(64), BlockHash: testTxHash(65), BlockNumber: 812,
		ContractType: ContractTypeCreateSmart, From: senderBase58,
		ValueSun: "3000000", FeeSun: "1234000", Succeeded: false,
	})
	if err != nil {
		t.Fatalf("decode a reverted paid deploy: %v", err)
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindTransactionFee || decoded.RecipientAddress != nil {
		t.Fatalf("reverted deploy = %#v, want only the fee and no recipient", decoded)
	}
}
