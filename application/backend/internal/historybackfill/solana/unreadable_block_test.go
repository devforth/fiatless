package solana

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// A block holding a transaction the source cannot read waits by name and spends no attempt, as the live scanner waits.
func TestAnUnreadableTransactionWaitsWithoutSpendingAnAttempt(t *testing.T) {
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {{Slots: []int64{900}, Exhausted: true}},
	}}
	blocks := &stubBlocks{err: &scan.ReadFailure{
		Reason: chainsolana.TransactionUnreadable, Err: errors.New("Solana slot 900: account key 1 is no key"),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_solana_transaction_unreadable" || !safe.BackPressure || page.Done {
		t.Fatalf("page %+v, err %v: want back-pressure history_solana_transaction_unreadable", page, err)
	}

	discovery.pages = map[string][]DiscoveryPage{walletAddress: {{Slots: []int64{900}, Exhausted: true}}}
	blocks.err = &scan.ReadFailure{Reason: chainsolana.NodeHistoryUnavailable, Err: errors.New("pruned")}
	if _, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil)); errors.As(err, &safe) &&
		safe.BackPressure {
		t.Fatalf("an ordinary read failure waited without spending an attempt: %v", err)
	}
}
