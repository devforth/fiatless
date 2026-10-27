package tron

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"fiatless/internal/historybackfill"
	"fiatless/pkg/services/tronscan"
)

type TronscanClient interface {
	ListTransactions(ctx context.Context, address string, startTS, endTS int64, start, limit int) (tronscan.TransactionPage, error)
	ListTRC20Transfers(ctx context.Context, address, contract string, startTS, endTS int64, start, limit int) (tronscan.TRC20Page, error)
	LatestBlock(ctx context.Context) (int64, error)
}

type TronscanDiscovery struct {
	client TronscanClient
	// The task log's account of a failed request, in place of its error, which can carry the URL.
	unavailable string
}

func NewTronscanDiscovery(client TronscanClient, unavailable string) (*TronscanDiscovery, error) {
	if client == nil {
		return nil, errors.New("Tron history discovery requires a Tronscan client")
	}
	return &TronscanDiscovery{client: client, unavailable: unavailable}, nil
}

// Only Tronscan's own failures carry its name; a node's never do. While our context lives every failure is
// Tronscan's, its client's timeout included: back-pressure, so an outage spends none of a wallet's attempts.
func (d *TronscanDiscovery) failed(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return historybackfill.Classify(ctx, "history_tron", err, sentinels...)
	}
	failure := historybackfill.BackPressure("history_tron_provider_unavailable", err)
	failure.Diagnostic = d.unavailable
	var status *tronscan.StatusError
	if !errors.As(err, &status) {
		return failure
	}
	failure.Diagnostic += fmt.Sprintf("; Tronscan answered HTTP %d for %s", status.Code, status.Path)
	if status.Code == http.StatusNotFound || status.Code == http.StatusBadRequest {
		// A path or query Tronscan does not serve is the setting, which no wait mends: it spends attempts.
		failure.Code, failure.BackPressure = "history_tron_tronscan_misconfigured", false
		failure.Diagnostic += ", which it does not serve: set TRONSCAN_BASE_URL to Tronscan's API base URL, " +
			"recreate the api, then run fiatless history-resume for each wallet whose history failed"
	}
	return failure
}

// Unbounded timestamp window: two blocks can share a millisecond, so the boundary is applied on block number.
func (d *TronscanDiscovery) BlocksForAddress(
	ctx context.Context, address string, offset, limit int,
) (DiscoveryPage, error) {
	if d == nil || d.client == nil {
		return DiscoveryPage{}, errors.New("Tron history discovery is not composed")
	}
	if strings.TrimSpace(address) == "" {
		return DiscoveryPage{}, errors.New("Tron history discovery requires an address")
	}
	// /api/transaction, not /api/transfer/trx: the latter has no row count and omits non-transfer contracts.
	page, err := d.client.ListTransactions(ctx, address, 0, 0, offset, limit)
	if err != nil {
		return DiscoveryPage{}, d.failed(ctx, err)
	}
	return discoveryPage(blocksOf(page.Rows, func(t tronscan.TransactionRow) int64 { return t.Block }),
		len(page.Rows), page.Total, limit), nil
}

func (d *TronscanDiscovery) BlocksForToken(
	ctx context.Context, address, contract string, offset, limit int,
) (DiscoveryPage, error) {
	if d == nil || d.client == nil {
		return DiscoveryPage{}, errors.New("Tron history discovery is not composed")
	}
	if strings.TrimSpace(address) == "" || strings.TrimSpace(contract) == "" {
		return DiscoveryPage{}, errors.New("Tron token discovery requires an address and a contract")
	}
	page, err := d.client.ListTRC20Transfers(ctx, address, contract, 0, 0, offset, limit)
	if err != nil {
		return DiscoveryPage{}, d.failed(ctx, err)
	}
	return discoveryPage(blocksOf(page.Transfers, func(t tronscan.TRC20Transfer) int64 { return t.Block }),
		len(page.Transfers), page.Total, limit), nil
}

// Tronscan indexes a block's transactions and TRC-20 transfers with the block itself.
func (d *TronscanDiscovery) IndexedThrough(ctx context.Context) (int64, error) {
	if d == nil || d.client == nil {
		return 0, errors.New("Tron history discovery is not composed")
	}
	tip, err := d.client.LatestBlock(ctx)
	if err != nil {
		return 0, d.failed(ctx, err)
	}
	return tip, nil
}

func blocksOf[T any](rows []T, block func(T) int64) []int64 {
	positions := make([]int64, 0, len(rows))
	for _, row := range rows {
		if height := block(row); height > 0 {
			positions = append(positions, height)
		}
	}
	return positions
}

func discoveryPage(blocks []int64, rows int, total int64, limit int) DiscoveryPage {
	return DiscoveryPage{
		Blocks: blocks, Rows: rows, Total: total,
		Exhausted: exhausted(rows, limit),
	}
}

// Judged on a short page, not on Tronscan's Total, which can move under a walk.
func exhausted(returned, limit int) bool {
	return limit <= 0 || returned < limit
}
