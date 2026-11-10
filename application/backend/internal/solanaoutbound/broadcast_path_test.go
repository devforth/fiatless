package solanaoutbound

import (
	"context"
	"encoding/base64"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

type broadcastNode struct {
	rent  int64
	trace []string
	sent  string
}

func (n *broadcastNode) Treasury(context.Context, string) (TreasuryBalance, error) {
	n.trace = append(n.trace, "treasury")
	return fundedTreasury, nil
}

func (n *broadcastNode) TokenBalance(context.Context, string, string) (uint64, error) {
	n.trace = append(n.trace, "tokens")
	return 1_000_000_000, nil
}

func (n *broadcastNode) DestinationAccountRent(context.Context, string, string) (int64, bool, error) {
	n.trace = append(n.trace, "rent")
	return n.rent, n.rent > 0, nil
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

func (n *broadcastNode) Simulate(context.Context, []byte) (any, error) {
	n.trace = append(n.trace, "simulate")
	return nil, nil
}

func (n *broadcastNode) BlockHeight(context.Context) (uint64, error) { return 100_000, nil }

func (n *broadcastNode) BlockHeightAt(context.Context, uint64) (uint64, error) {
	n.trace = append(n.trace, "heightAt")
	return 100_000, nil
}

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

	// A blockhash lives ~1 minute; taking it before the slow rent lookup or the dry run wastes that window.
	// The treasury and its token account are read first: the claim's gate needs them.
	if !slices.Equal(node.trace, []string{"treasury", "tokens", "rent", "simulate", "window", "send"}) {
		t.Fatalf("the lane called %v, want the treasury and its tokens read, the rent priced and the transfer run "+
			"dry before the blockhash is taken, and the send last", node.trace)
	}

	if got := f.intentScalar(t, "rent_lamports"); got != "2039280" {
		t.Fatalf("the signed intent carries rent %s, want the %d the node quoted",
			got, destinationRentLamports)
	}

	var recorded []byte
	if err := f.db.Raw(`
		SELECT signed_transaction_bytes FROM signed_transaction_intents
		 WHERE withdrawal_id = ?`, f.withdrawalID).Row().Scan(&recorded); err != nil {
		t.Fatalf("read the recorded signed transaction: %v", err)
	}
	if encoded := base64.StdEncoding.EncodeToString(recorded); encoded != node.sent {
		t.Fatalf("sent %q but recorded %q", node.sent, encoded)
	}

	// Only the scanner may settle; an accepted send stays broadcast.
	if got := f.status(t); got != "broadcast" {
		t.Fatalf("withdrawal is %s after an accepted send, want broadcast", got)
	}
}
