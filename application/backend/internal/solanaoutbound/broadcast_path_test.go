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
	// Runs inside the dry run: the scanner reads on meanwhile.
	duringDryRun func()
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

func (n *broadcastNode) DestinationOwner(context.Context, string) error {
	n.trace = append(n.trace, "owner")
	return nil
}

func (n *broadcastNode) Send(_ context.Context, encoded string) (SendOutcome, string, error) {
	n.trace = append(n.trace, "send")
	n.sent = encoded
	return SendAccepted, "sig", nil
}

func (n *broadcastNode) Simulate(context.Context, []byte) (any, error) {
	n.trace = append(n.trace, "simulate")
	if n.duringDryRun != nil {
		n.duringDryRun()
	}
	return nil, nil
}

func TestTheSPLWithdrawalPathPricesRentThenTakesABlockhashThenSendsTheRecordedBytes(t *testing.T) {
	f := newSPLFixture(t)
	node := &broadcastNode{rent: destinationRentLamports}
	var newest string
	node.duringDryRun = func() { newest = f.advanceScanner(t, scannedHeight+1) }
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
	// The treasury and its token account are read first: the claim's gate needs them. The owner before any rent.
	if !slices.Equal(node.trace, []string{"treasury", "tokens", "owner", "rent", "simulate", "send"}) {
		t.Fatalf("the lane called %v, want the treasury and its tokens read, the owner read, the rent priced and the "+
			"transfer run dry before the send", node.trace)
	}
	if got := f.scalar(t, `SELECT (signed.protocol_identity ->> 'recent_blockhash') || '@' || intent.signed_at_block_height
		  FROM solana_transaction_intents AS intent
		  JOIN signed_transaction_intents AS signed ON signed.id = intent.signed_transaction_intent_id
		 WHERE intent.withdrawal_id = ?`, f.withdrawalID); got != newest+"@100001" {
		t.Fatalf("signed under %s, want the block the scanner read during the dry run: %s@100001", got, newest)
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
