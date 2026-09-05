package evm

import (
	"errors"
	"strings"
	"testing"

	"github.com/google/uuid"
)

// TestDecodeEmitsInternalTransfersKeyedAsHistoryDoes pins the live key for an
// internal transfer, its place after the root event, that a zero-value entry
// is a valid observation with no event, and that the historical trace stream
// produces the identical event for the same transfer.
func TestDecodeEmitsInternalTransfersKeyedAsHistoryDoes(t *testing.T) {
	const (
		tx     = "0xabababababababababababababababababababababababababababababababab"
		block  = "0xcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
		from   = "0x1000000000000000000000000000000000000001"
		to     = "0x2000000000000000000000000000000000000002"
		wallet = "0x4000000000000000000000000000000000000004"
	)
	native := Asset{ChainAssetID: uuid.New(), Decimals: 18}
	recipient := to
	decoded, err := mustDecoder(t, native, nil).Decode(Observation{
		TxHash: tx, BlockHash: block, BlockNumber: 1, TransactionIndex: 0, From: from, To: &recipient,
		ValueAtomic: "7", FeeAtomic: "0", Input: "0x", Succeeded: true,
		InternalTransfers: []InternalTransfer{
			{TracePath: "3", From: to, To: wallet, ValueAtomic: "5"},
			{TracePath: "0_1", From: to, To: wallet, ValueAtomic: "0"},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(decoded.Events) != 2 || decoded.Events[0].EventKey != "evm:"+tx+":native:root" ||
		decoded.Events[1].EventKey != "evm:"+tx+":native:trace:3" || decoded.Events[1].EventKind != EventKindNativeTransfer {
		t.Fatalf("events = %#v", decoded.Events)
	}
	assertTransferEffects(t, decoded.Events[1].Effects, native.ChainAssetID, to, wallet, "-5", "5", "-0.000000000000000005", "0.000000000000000005")

}

func TestDecodeRefusesInternalTransfersItCannotTrust(t *testing.T) {
	const (
		tx     = "0xabababababababababababababababababababababababababababababababab"
		block  = "0xcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcdcd"
		from   = "0x1000000000000000000000000000000000000001"
		to     = "0x2000000000000000000000000000000000000002"
		wallet = "0x4000000000000000000000000000000000000004"
		zero   = "0x0000000000000000000000000000000000000000"
	)
	good := InternalTransfer{TracePath: "3", From: to, To: wallet, ValueAtomic: "5"}
	tests := []struct {
		name      string
		succeeded bool
		transfers []InternalTransfer
		want      string
	}{
		{"reverted transaction with transfers", false, []InternalTransfer{good}, "reverted transaction contains internal transfers"},
		{"duplicate path", true, []InternalTransfer{good, good}, "duplicate internal transfer path 3"},
		{"non-canonical path", true, []InternalTransfer{{TracePath: "03", From: to, To: wallet, ValueAtomic: "5"}}, "trace path"},
		{"zero sender", true, []InternalTransfer{{TracePath: "3", From: zero, To: wallet, ValueAtomic: "5"}}, "trace sender address cannot be zero"},
		{"malformed value", true, []InternalTransfer{{TracePath: "3", From: to, To: wallet, ValueAtomic: "0x5"}}, "trace value"},
	}
	decoder := mustDecoder(t, Asset{ChainAssetID: uuid.New(), Decimals: 18}, nil)
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			recipient := to
			_, err := decoder.Decode(Observation{
				TxHash: tx, BlockHash: block, BlockNumber: 1, TransactionIndex: 0, From: from, To: &recipient,
				ValueAtomic: "0", FeeAtomic: "0", Input: "0x", Succeeded: test.succeeded, InternalTransfers: test.transfers,
			})
			if !errors.Is(err, ErrInvalidObservation) || !strings.Contains(err.Error(), test.want) {
				t.Fatalf("error = %v, want ErrInvalidObservation naming %q", err, test.want)
			}
		})
	}
}
