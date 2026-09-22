package tronoutbound

import (
	"bytes"
	"context"
	"testing"

	api "fiatless/pkg/proto/tron/api"
	core "fiatless/pkg/proto/tron/core"
)

// answeringNode is a node that actually answers a broadcast. Every other node
// fake in this package fails the send -- stubNode returns an error, and the
// adoption fixture's node is built to be ambiguous -- so the two branches where
// a node gives a definite answer had never run.
type answeringNode struct {
	accepted bool
	// wire is the exact bytes handed to the network.
	wire []byte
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

// Worker.ProcessNext's send callback has three branches -- an error is
// ambiguous, a true is accepted, a false is rejected -- and the distinction is
// the whole reason the callback exists: a rejection that was really an unknown
// admits a SECOND signing of the same withdrawal, which on Tron means paying
// twice. Only the ambiguous branch had a test, because every node fake in this
// package fails the send.
func TestADefiniteAnswerFromTheNodeIsRecordedAsGivenAndTheWireIsTheRecord(t *testing.T) {
	for _, test := range []struct {
		name string
		// accepted is what the node answers.
		accepted bool
		// wantWithdrawal, wantAttempt and wantCode are the whole observable
		// difference between the two branches. A status-only assertion passes on
		// a lane that recorded the wrong reason, and the reason is what an
		// operator reads at 3am.
		wantWithdrawal, wantAttempt, wantCode string
	}{
		{
			name: "the node acknowledged it", accepted: true,
			wantWithdrawal: "broadcast", wantAttempt: "accepted", wantCode: "<null>",
		},
		{
			// Rejected is NOT requeued: this lane broadcasts under HoldInSigning
			// because a signed Tron transaction carries a reference block and an
			// expiration, so it can still reach the network by another route.
			// Only the expiry proof may conclude it never landed. Requeue here
			// and the withdrawal is signed a second time while the first is
			// still live -- paying twice.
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

			// The attempt row is the record of what the node said, and the only
			// place the distinction survives.
			if got := f.text(t, `
				SELECT status || ' ' || COALESCE(safe_error_code, '<null>')
				    || ' ' || COALESCE(provider_reference, '<null>')
				  FROM outbound_broadcast_attempts
				 WHERE withdrawal_id = ?`, f.withdrawalID); got !=
				test.wantAttempt+" "+test.wantCode+" tron-node-1" {
				t.Fatalf("the attempt records %q, want %q", got,
					test.wantAttempt+" "+test.wantCode+" tron-node-1")
			}

			// What went on the wire is byte-for-byte what the database holds as
			// the record of it. Anything else and the row reconciliation will
			// match against the chain describes a transaction never sent.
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
