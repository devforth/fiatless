package tron

import (
	"errors"
	"testing"

	"fiatless/internal/models"
)

// TRX also moves through a CONTRACT CALL, in two places the decoder never read
// until 2026-09-14: the call's own call_value (TRX sent along with the call),
// and the callee's internal transactions (TRX it sends on, or back). On Nile the
// treasury paid 100 TRX into a contract whose refunds came back internally, and
// the ledger recorded only the fee -- 4547 SUN adrift after everything else
// reconciled to the sun. The two must be decoded together: the outflow without
// the refund is worse than neither.

// TestDecodeCallValueIsANativeTransferToTheContract: call_value is a native
// transfer from the caller to the contract, exactly like a TransferContract's
// amount, and the fee posts beside it.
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

// TestDecodeRevertedCallValueChargesOnlyFee: on a revert the call_value never
// left the caller, and Tron still charges the energy.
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

// TestDecodeInternalTransfersPostBothLegs: each internal TRX transfer is a
// native transfer keyed by its position, with a debit and a credit, in the same
// shape the EVM decoder gives a trace (evm:<hash>:native:trace:<path>).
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
	// Keyed by the position in the transaction info, not by a dense count, so
	// legs the source skipped (TRC-10, rejected) do not shift the keys of the
	// ones it kept.
	if decoded.Events[1].EventKey != "tron:"+hash+":native:internal:3" {
		t.Fatalf("second internal event key = %q", decoded.Events[1].EventKey)
	}
}

// TestDecodeInternalTransfersSkipWhatMovesNothing: a zero-value leg and a
// contract paying itself change no balance, and neither is a reason to refuse
// a block -- a decoder that wedges the chain on valid traffic is the failure
// this repository has met before.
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

// TestDecodeInternalTransfersRefuseTheWrongShape pins the source contract: no
// internal transfer on a reverted transaction (they were rolled back and the
// source must not surface them), none on a contract type that cannot make a
// call, no duplicate position, no zero-address sender, no signed value.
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
