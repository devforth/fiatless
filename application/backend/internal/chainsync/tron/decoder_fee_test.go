package tron

import "testing"

// TestDecodeAZeroFeeTransactionRecordsItsFeeAsZero.
//
// Tron is the one family here where a transaction can cost nothing: an account
// with free or staked bandwidth pays no SUN for a transfer. Until 2026-09-14
// the decoder set the transaction's Fee only inside the branch that emits the
// fee EFFECT, so a free transaction reached chain_transactions with fee NULL --
// which the ledger reads as "not known yet", never as zero. Both settlements
// key on that: the withdrawal settlement selects only `fee IS NOT NULL` and so
// silently never settled a free payout (the row sat in `broadcast` with its
// holds forever), and the sweep settlement refused the empty fee as a
// conflict, ten times a minute. On Nile the first sweep and the first
// withdrawal that ever reached the chain were both free, and both stuck.
//
// A known fee of zero is a fee. The effect is still omitted -- a zero
// balance_delta moves nothing -- but the transaction's own fee is recorded.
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
