package tron

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	"github.com/devforth/fiatless/application/backend/internal/services/tronscan"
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
	if errors.Is(err, httpclient.ErrResponseTooLarge) || errors.Is(err, httpclient.ErrTooManyRows) {
		// The same page is asked again on every read, so no wait mends it.
		return &historybackfill.SafeError{Code: "history_tron_response_too_large", Cause: err,
			PublicMessage: "Wallet history synchronization cannot verify this provider response.",
			Diagnostic: fmt.Sprintf("Tronscan at TRONSCAN_BASE_URL answered a page past %d MiB or longer than "+
				"asked, more than any page of transactions holds: point it at Tronscan's API, then run fiatless "+
				"history-resume for this wallet", tronscan.MaxResponseBytes>>20)}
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

// The boundary is applied on block number; end, a block time, only bounds a window past Tronscan's offset ceiling.
func (d *TronscanDiscovery) BlocksForAddress(
	ctx context.Context, address string, end int64, offset, limit int,
) (DiscoveryPage, error) {
	if d == nil || d.client == nil {
		return DiscoveryPage{}, errors.New("Tron history discovery is not composed")
	}
	if strings.TrimSpace(address) == "" {
		return DiscoveryPage{}, errors.New("Tron history discovery requires an address")
	}
	// /api/transaction, not /api/transfer/trx: the latter has no row count and omits non-transfer contracts.
	page, err := d.client.ListTransactions(ctx, address, 0, end, offset, limit)
	if err != nil {
		return DiscoveryPage{}, d.failed(ctx, err)
	}
	return discoveryPage(page.Rows, func(t tronscan.TransactionRow) (int64, int64) { return t.Block, t.Timestamp },
		page.Total, limit), nil
}

func (d *TronscanDiscovery) BlocksForToken(
	ctx context.Context, address, contract string, end int64, offset, limit int,
) (DiscoveryPage, error) {
	if d == nil || d.client == nil {
		return DiscoveryPage{}, errors.New("Tron history discovery is not composed")
	}
	if strings.TrimSpace(address) == "" || strings.TrimSpace(contract) == "" {
		return DiscoveryPage{}, errors.New("Tron token discovery requires an address and a contract")
	}
	page, err := d.client.ListTRC20Transfers(ctx, address, contract, 0, end, offset, limit)
	if err != nil {
		return DiscoveryPage{}, d.failed(ctx, err)
	}
	return discoveryPage(page.Transfers, func(t tronscan.TRC20Transfer) (int64, int64) { return t.Block, t.BlockTS },
		page.Total, limit), nil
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

// Rows come newest first, so the last one is the oldest; a block's rows share its time.
func discoveryPage[T any](rows []T, row func(T) (block, at int64), total int64, limit int) DiscoveryPage {
	page := DiscoveryPage{Blocks: make([]int64, 0, len(rows)), Rows: len(rows), Total: total,
		Exhausted: exhausted(len(rows), limit)}
	for _, each := range rows {
		if height, _ := row(each); height > 0 {
			page.Blocks = append(page.Blocks, height)
		}
	}
	if len(rows) > 0 {
		_, page.Oldest = row(rows[len(rows)-1])
		for _, each := range rows {
			if _, at := row(each); at == page.Oldest {
				page.OldestRows++
			}
		}
	}
	return page
}

// Judged on a short page, not on Tronscan's Total, which can move under a walk.
func exhausted(returned, limit int) bool {
	return limit <= 0 || returned < limit
}
