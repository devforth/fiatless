package bitcoinoutbound

import (
	"errors"
	"fmt"
	"testing"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
)

func TestSendErrorClassification(t *testing.T) {
	for name, testCase := range map[string]struct {
		err  error
		want SendOutcome
	}{
		"already in the utxo set is a confirmed send": {
			err:  &chainbitcoin.RPCError{Code: -27, Message: "Transaction already in block chain"},
			want: SendAccepted,
		},
		"rejected by network rules is a refusal": {
			err:  &chainbitcoin.RPCError{Code: -26, Message: "dust"},
			want: SendRejected,
		},
		"a mempool conflict is a refusal": {
			err:  &chainbitcoin.RPCError{Code: -26, Message: "txn-mempool-conflict"},
			want: SendRejected,
		},
		"missing inputs is a refusal": {
			err:  &chainbitcoin.RPCError{Code: -25, Message: "bad-txns-inputs-missingorspent"},
			want: SendRejected,
		},
		"a transport failure is unknown": {
			err:  errors.New("connection reset by peer"),
			want: SendAmbiguous,
		},
		"a wrapped transport failure is still unknown": {
			err:  fmt.Errorf("post to node: %w", errors.New("context deadline exceeded")),
			want: SendAmbiguous,
		},
	} {
		t.Run(name, func(t *testing.T) {
			outcome, _, _ := classifySendError(testCase.err)
			if outcome != testCase.want {
				t.Fatalf("classified %v as %s, want %s", testCase.err, outcome, testCase.want)
			}
		})
	}
}
