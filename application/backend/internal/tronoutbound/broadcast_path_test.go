package tronoutbound

import (
	"bytes"
	"context"
	"testing"

	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

type answeringNode struct {
	fundedTreasury
	accepted bool
	wire     []byte
}

func (n *answeringNode) NowBlock(context.Context) (*api.BlockExtention, error) {
	return &api.BlockExtention{
		Blockid:     make([]byte, 32),
		BlockHeader: &core.BlockHeader{RawData: &core.BlockHeaderRaw{Number: 7}},
	}, nil
}

func (n *answeringNode) BroadcastRaw(_ context.Context, wire []byte) (bool, string, error) {
	n.wire = bytes.Clone(wire)
	return n.accepted, "tron-node-1", nil
}

func TestADefiniteAnswerFromTheNodeIsRecordedAsGivenAndTheWireIsTheRecord(t *testing.T) {
	for _, test := range []struct {
		name                                  string
		accepted                              bool
		wantWithdrawal, wantAttempt, wantCode string
	}{
		{
			name: "the node acknowledged it", accepted: true,
			wantWithdrawal: "broadcast", wantAttempt: "accepted", wantCode: "<null>",
		},
		{
			// Not requeued: the signed bytes can still reach the network another way until they expire.
			name: "the node refused it", accepted: false,
			wantWithdrawal: "signing", wantAttempt: "rejected", wantCode: "node_rejected",
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			f := newAdoptionFixture(t)
			node := &answeringNode{accepted: test.accepted}

			if err := f.workerWith(t, node).ProcessNext(context.Background()); err != nil {
				t.Fatalf("process a Tron withdrawal: %v", err)
			}

			if got := f.text(t, `SELECT status FROM withdrawals WHERE id = ?`,
				f.withdrawalID); got != test.wantWithdrawal {
				t.Fatalf("withdrawal is %s, want %s", got, test.wantWithdrawal)
			}

			if got := f.text(t, `
				SELECT status || ' ' || COALESCE(safe_error_code, '<null>')
				    || ' ' || COALESCE(provider_reference, '<null>')
				  FROM outbound_broadcast_attempts
				 WHERE withdrawal_id = ?`, f.withdrawalID); got !=
				test.wantAttempt+" "+test.wantCode+" tron-node-1" {
				t.Fatalf("the attempt records %q, want %q", got,
					test.wantAttempt+" "+test.wantCode+" tron-node-1")
			}

			var recorded []byte
			if err := f.db.Raw(`
				SELECT signed_transaction_bytes FROM signed_transaction_intents
				 WHERE withdrawal_id = ?`, f.withdrawalID).Row().Scan(&recorded); err != nil {
				t.Fatalf("read the recorded signed transaction: %v", err)
			}
			if !bytes.Equal(recorded, node.wire) {
				t.Fatalf("sent %d bytes, recorded %d, and they differ",
					len(node.wire), len(recorded))
			}
		})
	}
}
