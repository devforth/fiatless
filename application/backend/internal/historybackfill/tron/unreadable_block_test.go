package tron

import (
	"context"
	"errors"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// A block whose contract the source cannot read waits by name and spends no attempt, as the live scanner waits.
func TestAnUnreadableBlockWaitsWithoutSpendingAnAttempt(t *testing.T) {
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900}}}
	blocks := &stubBlocks{err: &scan.ReadFailure{
		Reason: chaintron.ContractUnreadable, Err: errors.New("Tron block 900: protobuf-java refuses this encoding"),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	page, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_tron_contract_unreadable" || !safe.BackPressure || page.Done {
		t.Fatalf("page %+v, err %v: want back-pressure history_tron_contract_unreadable", page, err)
	}

	blocks.err = errors.New("node unavailable")
	if _, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil)); errors.As(err, &safe) &&
		safe.BackPressure {
		t.Fatalf("an ordinary read failure waited without spending an attempt: %v", err)
	}
}
