package bitcoin

import (
	"context"
	"errors"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
)

type NodeHashes interface {
	BlockHash(ctx context.Context, position uint64) (string, error)
}

// Pages of the address's confirmed history a probe reads, newest first, before it gives up.
const freshnessPages = 8

// Fresh: no confirmed transaction at or below the floor. What came after it, a first deposit or one still in the
// mempool, is the scanner's.
type Freshness struct {
	index Discovery
	node  NodeHashes
}

var _ historybackfill.FreshnessProbe = (*Freshness)(nil)

func NewFreshness(index Discovery, node NodeHashes) (*Freshness, error) {
	if index == nil || node == nil {
		return nil, errors.New("Bitcoin freshness probe requires the address index and the node")
	}
	return &Freshness{index: index, node: node}, nil
}

func (f *Freshness) Fresh(ctx context.Context, address string, floor int64) error {
	// An index behind the floor lists none of the blocks it has not read, which reads exactly like none at all.
	tip, err := f.index.TipHeight(ctx)
	if err != nil {
		return historybackfill.ProbeUnavailable(ctx, "history_bitcoin", err)
	}
	if tip < floor {
		return historybackfill.ProbeUnavailable(ctx, "history_bitcoin",
			fmt.Errorf("the address index is at height %d, below the floor %d", tip, floor))
	}
	// Another network's index lists no transaction for any address.
	indexed, err := f.index.BlockHashAt(ctx, floor)
	if err != nil {
		return historybackfill.ProbeUnavailable(ctx, "history_bitcoin", err)
	}
	ours, err := f.node.BlockHash(ctx, uint64(floor)) //nolint:gosec // G115: every floor is 0 or more
	if err != nil {
		return historybackfill.ProbeUnavailable(ctx, "history_bitcoin", err)
	}
	if bareHash(indexed) == "" || bareHash(indexed) != bareHash(ours) {
		return historybackfill.ProbeUnavailable(ctx, "history_bitcoin", fmt.Errorf(
			"the address index has block %q at height %d, the node %q", indexed, floor, ours))
	}
	lastSeen := ""
	for range freshnessPages {
		page, err := f.index.Transactions(ctx, address, lastSeen)
		if err != nil {
			return historybackfill.ProbeUnavailable(ctx, "history_bitcoin", err)
		}
		for _, transaction := range page.Transactions {
			if transaction.Confirmed && transaction.Height <= floor {
				return historybackfill.UsedBefore(fmt.Errorf(
					"%s has transaction %s at height %d, at or below the floor %d",
					address, transaction.TxID, transaction.Height, floor))
			}
		}
		if page.Exhausted || len(page.Transactions) == 0 {
			return nil
		}
		lastSeen = page.Transactions[len(page.Transactions)-1].TxID
	}
	return historybackfill.PermanentFailure("history_bitcoin_address_too_busy", fmt.Errorf(
		"%s has more than %d confirmed transactions above the floor %d", address, freshnessPages*esploraPageSize, floor))
}
