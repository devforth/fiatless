package bitcoinoutbound

import (
	"errors"
	"fmt"
	"testing"

	chainbitcoin "fiatless/internal/chainsync/bitcoin"
)

// TestSendErrorClassification is the most expensive mapping in the lane.
//
// A refusal read as acceptance marks the withdrawal broadcast under a txid that
// will never confirm, and nothing looks at it again — the coins stay reserved
// (migration 42 will not release them) and the payment is never made. An
// acceptance read as a refusal is the mirror: the lane re-signs an obligation
// that a confirmed transaction already met.
//
// The codes are Bitcoin Core's own. -27 is RPC_VERIFY_ALREADY_IN_UTXO_SET, which
// means the transaction is already mined. -26 is RPC_VERIFY_REJECTED, "rejected
// by network rules" — the generic refusal that carries dust, min-relay-fee,
// txn-mempool-conflict and already-spent inputs. There is no code for "already
// in the mempool": Core returns the txid for that, so it never reaches here.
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
		// A transport failure never reached a decision. The transaction may be
		// propagating right now, so it cannot be called rejected.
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
