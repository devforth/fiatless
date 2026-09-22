package tron

import "testing"

func TestDecodeAZeroFeeTransactionRecordsItsFeeAsZero(t *testing.T) {
	decoder, _, _ := testDecoder(t)
	recipient := payeeBase58
	decoded, err := decoder.Decode(Observation{
		TxHash: testTxHash(60), BlockHash: testTxHash(61), BlockNumber: 900,
		ContractType: ContractTypeTransfer, From: senderBase58, To: &recipient,
		ValueSun: "41680000", FeeSun: "0", Succeeded: true,
	})
	if err != nil {
		t.Fatalf("decode a free transfer: %v", err)
	}
	if decoded.Fee == nil || decoded.Fee.String() != "0" || decoded.RawFee == nil || *decoded.RawFee != "0" {
		t.Fatalf("fee = %v raw=%v, want a KNOWN fee of zero, not an unknown one", decoded.Fee, decoded.RawFee)
	}
	for _, event := range decoded.Events {
		if event.EventKind == EventKindTransactionFee {
			t.Fatalf("a zero fee produced a fee event: %#v", event)
		}
	}
	if len(decoded.Events) != 1 || decoded.Events[0].EventKind != EventKindNativeTransfer {
		t.Fatalf("events = %#v, want only the transfer", decoded.Events)
	}
}
