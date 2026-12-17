package solana

import (
	"context"
	"errors"
	"fmt"
	"testing"

	solanaclient "github.com/devforth/fiatless/application/backend/internal/blockchains/solana/client"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chainsolana "github.com/devforth/fiatless/application/backend/internal/chainsync/solana"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

// The same slot is read on every attempt: spending them all only delayed the same failure, without its name.
func TestASlotPastTheCeilingFailsTheWalletByName(t *testing.T) {
	discovery := &stubDiscovery{pages: map[string][]DiscoveryPage{
		walletAddress: {{Slots: []int64{900}, Exhausted: true}},
	}}
	blocks := &stubBlocks{err: &scan.ReadFailure{Reason: chainsolana.NodeResponseTooLarge, Err: fmt.Errorf(
		"read Solana slot 900: %w", errors.Join(fmt.Errorf("%w: getBlock answered with more than 256 MiB",
			solanaclient.ErrResponseTooLarge), errors.New("could not decode body to rpc response")))}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Retryable || safe.Code != "history_solana_response_too_large" {
		t.Fatalf("got %v, want a permanent history_solana_response_too_large", err)
	}
}
