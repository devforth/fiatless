package tron

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	chaintron "github.com/devforth/fiatless/application/backend/internal/chainsync/tron"
	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/services/tronscan"
)

// The same block is read on every attempt: spending them all only delayed the same failure, without its name.
func TestABlockPastTheReceiveLimitFailsTheWalletByName(t *testing.T) {
	discovery := &stubDiscovery{trx: map[int][]int64{0: {900}}}
	blocks := &stubBlocks{err: &scan.ReadFailure{
		Reason: chaintron.NodeResponseTooLarge, Err: errors.New("read Tron transaction info for block 900: too large"),
	}}
	adapter, blockchainID := newTestAdapter(t, discovery, blocks, nil)

	_, err := adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
	var safe *historybackfill.SafeError
	if !errors.As(err, &safe) || safe.Code != "history_tron_response_too_large" || safe.Retryable {
		t.Fatalf("got %v, want a permanent history_tron_response_too_large", err)
	}
}

type oversizedTronscan struct{ refusal error }

func (o oversizedTronscan) ListTransactions(context.Context, string, int64, int64, int, int) (tronscan.TransactionPage, error) {
	return tronscan.TransactionPage{}, fmt.Errorf("tronscan /api/transaction: %w", o.refusal)
}

func (oversizedTronscan) ListTRC20Transfers(
	context.Context, string, string, int64, int64, int, int,
) (tronscan.TRC20Page, error) {
	return tronscan.TRC20Page{}, errors.New("not asked")
}

func (oversizedTronscan) LatestBlock(context.Context) (int64, error) { return 5000, nil }

// A Tronscan page cut at 32 MiB read as malformed and waited forever as an outage; past the ceiling, or longer
// than asked, it is named.
func TestATronscanPagePastTheCeilingFailsTheWalletByName(t *testing.T) {
	for _, refusal := range []error{
		fmt.Errorf("read response: %w: more than %d bytes", httpclient.ErrResponseTooLarge, tronscan.MaxResponseBytes),
		fmt.Errorf("malformed response: %w: more than 50", httpclient.ErrTooManyRows),
	} {
		discovery, err := NewTronscanDiscovery(oversizedTronscan{refusal: refusal}, tronscanUnavailable)
		if err != nil {
			t.Fatal(err)
		}
		adapter, blockchainID := newPagedTestAdapter(t, discovery,
			&stubBlocks{blocks: map[uint64]scan.BlockEnvelope[chaintron.Observation]{}}, nil)

		_, err = adapter.FetchPage(context.Background(), testJob(t, blockchainID, 1000, nil))
		var safe *historybackfill.SafeError
		if !errors.As(err, &safe) || safe.Code != "history_tron_response_too_large" || safe.Retryable ||
			!errors.Is(err, errors.Unwrap(refusal)) || !strings.Contains(safe.Diagnostic, "TRONSCAN_BASE_URL") ||
			!strings.Contains(safe.Diagnostic, "history-resume") {
			t.Fatalf("got %v (diagnostic %q), want a permanent history_tron_response_too_large naming its next step",
				err, safe.Diagnostic)
		}
	}
}
