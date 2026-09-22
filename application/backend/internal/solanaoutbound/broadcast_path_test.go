package solanaoutbound

import (
	"context"
	"encoding/base64"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

// broadcastNode records the ORDER of the calls the lane makes. A static fake
// answers the same whichever order it is asked in, so an ordering invariant is
// invisible to one -- and this lane has an ordering invariant that is documented
// in a comment and was asserted nowhere.
type broadcastNode struct {
	rent  int64
	trace []string
	// sent is the exact wire the lane handed the cluster.
	sent string
}

func (n *broadcastNode) DestinationAccountRent(context.Context, string, string) (int64, error) {
	n.trace = append(n.trace, "rent")
	return n.rent, nil
}

func (n *broadcastNode) Window(context.Context) (BlockhashWindow, error) {
	n.trace = append(n.trace, "window")
	return BlockhashWindow{
		Blockhash: testBlockhash, CurrentHeight: 100_000, LastValidBlockHeight: 100_100,
	}, nil
}

func (n *broadcastNode) Send(_ context.Context, encoded string) (SendOutcome, string, error) {
	n.trace = append(n.trace, "send")
	n.sent = encoded
	return SendAccepted, "sig", nil
}

func (n *broadcastNode) BlockHeight(context.Context) (uint64, error) { return 100_000, nil }

func (n *broadcastNode) BlockHeightAt(context.Context, uint64) (uint64, error) {
	n.trace = append(n.trace, "heightAt")
	return 100_000, nil
}

// Worker.ProcessNext is the whole Solana withdrawal path: claim, price the
// destination's token account, take a blockhash, sign, send. It had exactly one
// test call site, and that one asserts a refusal at the rent step -- so the
// blockhash, the signing and the broadcast had never executed under test on this
// chain. Store.PrepareSignedTransaction and Store.Broadcast are well covered;
// what is not covered is the worker WIRING them, and three of the mistakes
// available there cost real money.
func TestTheSPLWithdrawalPathPricesRentThenTakesABlockhashThenSendsTheRecordedBytes(t *testing.T) {
	f := newSPLFixture(t)
	node := &broadcastNode{rent: destinationRentLamports}
	worker, err := NewWorker(f.store, node, f.signer, WorkerConfig{
		Owner: "solana-broadcast", NetworkIDs: []uuid.UUID{f.blockchainID},
		LeaseDuration: time.Minute, FeeLamports: 5000,
		RetryDelay: time.Second, ProviderID: "solana-rpc",
	})
	if err != nil {
		t.Fatalf("build the worker: %v", err)
	}

	if err := worker.ProcessNext(context.Background()); err != nil {
		t.Fatalf("process an SPL withdrawal: %v", err)
	}

	// The order is the invariant. A blockhash is perishable -- 150 blocks, about
	// a minute -- and the rent lookup is a slow round trip to the cluster. Taking
	// the blockhash first spends part of its life waiting for the rent answer,
	// and the withdrawal strands when the window closes mid-signing. Swap the two
	// statements and nothing else in this suite notices.
	if !slices.Equal(node.trace, []string{"rent", "window", "send"}) {
		t.Fatalf("the lane called %v, want the rent priced before the blockhash is "+
			"taken and the send last", node.trace)
	}

	// The rent the NODE answered has to be the rent that was signed for. The
	// store is proven to use whatever it is handed; nothing proved the worker
	// hands it what it just read. Drop it and an SPL withdrawal to a destination
	// with no token account is signed underfunded: the cluster rejects it, the
	// hold stays, the withdrawal strands.
	if got := f.intentScalar(t, "rent_lamports"); got != "2039280" {
		t.Fatalf("the signed intent carries rent %s, want the %d the node quoted",
			got, destinationRentLamports)
	}

	// What went on the wire is byte-for-byte what the database holds as the
	// record of it. Anything else and the row that will be reconciled against
	// the chain describes a transaction that was never sent.
	var recorded []byte
	if err := f.db.Raw(`
		SELECT signed_transaction_bytes FROM signed_transaction_intents
		 WHERE withdrawal_id = ?`, f.withdrawalID).Row().Scan(&recorded); err != nil {
		t.Fatalf("read the recorded signed transaction: %v", err)
	}
	if encoded := base64.StdEncoding.EncodeToString(recorded); encoded != node.sent {
		t.Fatalf("sent %q but recorded %q", node.sent, encoded)
	}

	// A send the cluster accepted leaves the withdrawal awaiting inclusion, not
	// settled: only the scanner may conclude that.
	if got := f.status(t); got != "broadcast" {
		t.Fatalf("withdrawal is %s after an accepted send, want broadcast", got)
	}
}
