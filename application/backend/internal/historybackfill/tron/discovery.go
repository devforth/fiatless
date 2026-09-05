package tron

import (
	"context"
	"errors"
	"strings"

	"fiatless/pkg/services/tronscan"
)

// TronscanClient is the discovery surface this adapter needs.
type TronscanClient interface {
	ListTransactions(ctx context.Context, address string, startTS, endTS int64, start, limit int) (tronscan.TransactionPage, error)
	ListTRC20Transfers(ctx context.Context, address, contract string, startTS, endTS int64, start, limit int) (tronscan.TRC20Page, error)
}

// TronscanDiscovery answers "which blocks has this address appeared in", and
// returns block numbers only: the node is the authority on their contents.
type TronscanDiscovery struct {
	client TronscanClient
}

func NewTronscanDiscovery(client TronscanClient) (*TronscanDiscovery, error) {
	if client == nil {
		return nil, errors.New("Tron history discovery requires a Tronscan client")
	}
	return &TronscanDiscovery{client: client}, nil
}

// BlocksForAddress returns the blocks of one page of native TRX activity, and
// whether the walk is exhausted. The timestamp window is unbounded: two blocks
// can share a millisecond, so the caller applies the boundary on block number.
func (d *TronscanDiscovery) BlocksForAddress(
	ctx context.Context, address string, offset, limit int,
) (DiscoveryPage, error) {
	if d == nil || d.client == nil {
		return DiscoveryPage{}, errors.New("Tron history discovery is not composed")
	}
	if strings.TrimSpace(address) == "" {
		return DiscoveryPage{}, errors.New("Tron history discovery requires an address")
	}
	// /api/transaction, not /api/transfer/trx: the transfer endpoint reports no
	// row count, which verifyWalkCoverage needs, and omits every contract type
	// that is not a TRX transfer.
	page, err := d.client.ListTransactions(ctx, address, 0, 0, offset, limit)
	if err != nil {
		return DiscoveryPage{}, err
	}
	return discoveryPage(blocksOf(page.Rows, func(t tronscan.TransactionRow) int64 { return t.Block }),
		len(page.Rows), page.Total, limit), nil
}

// BlocksForToken is the same walk for one TRC-20 contract.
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
		return DiscoveryPage{}, err
	}
	return discoveryPage(blocksOf(page.Transfers, func(t tronscan.TRC20Transfer) int64 { return t.Block }),
		len(page.Transfers), page.Total, limit), nil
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

// discoveryPage carries the row count and the reported total through unjudged;
// only the adapter knows the offset this page started at.
func discoveryPage(blocks []int64, rows int, total int64, limit int) DiscoveryPage {
	return DiscoveryPage{
		Blocks: blocks, Rows: rows, Total: total,
		Exhausted: exhausted(rows, limit),
	}
}

// exhausted reports whether this was the last page, judged on a short page
// rather than on Tronscan's Total, which can move under a walk.
func exhausted(returned, limit int) bool {
	return limit <= 0 || returned < limit
}
