package tronoutbound

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"

	"github.com/devforth/fiatless/application/backend/pkg/services/tronscan"
)

// The second source an expired payout's absence needs before it ends (owner, round 31): a node that leaves a landed
// payout out of its block body proves it absent on its own (TRON-39).
type AbsenceWitness interface {
	// nil only when an index read past block holds none of txIDs; any other answer keeps the payout and its holds.
	ConfirmAbsent(ctx context.Context, block int64, txIDs []string) error
}

var (
	ErrTronscanOtherNetwork = errors.New("Tronscan at TRONSCAN_BASE_URL serves another network")
	ErrTronscanBehind       = errors.New("Tronscan has not indexed past the block the absence proof stands on")
	ErrTronscanHoldsTheSend = errors.New("Tronscan holds a send of the payout that the node's blocks do not")
	ErrTronscanUnanswered   = errors.New("Tronscan did not answer")
)

type TronscanIndex interface {
	BlockByNumber(ctx context.Context, number int64) (tronscan.Block, bool, error)
	LatestBlock(ctx context.Context) (int64, error)
	TransactionKnown(ctx context.Context, txID string) (bool, error)
}

type TronscanWitness struct {
	index TronscanIndex
	// The genesis id's last four bytes, as chain_runtime_identities stores them: a Tronscan of another network knows
	// none of this one's sends.
	reference string
	verified  atomic.Bool
}

func NewTronscanWitness(index TronscanIndex, reference string) (*TronscanWitness, error) {
	suffix := strings.TrimPrefix(reference, "0x")
	if index == nil || len(suffix) != 8 || strings.Trim(suffix, "0123456789abcdef") != "" {
		return nil, errors.New("a Tronscan witness needs an index and the network's reference")
	}
	return &TronscanWitness{index: index, reference: suffix}, nil
}

func (w *TronscanWitness) ConfirmAbsent(ctx context.Context, block int64, txIDs []string) error {
	if !w.verified.Load() {
		genesis, listed, err := w.index.BlockByNumber(ctx, 0)
		if err != nil {
			return fmt.Errorf("%w: its genesis block: %w", ErrTronscanUnanswered, err)
		}
		hash := strings.ToLower(genesis.Hash)
		if !listed || len(hash) != 64 || !strings.HasSuffix(hash, w.reference) {
			return ErrTronscanOtherNetwork
		}
		w.verified.Store(true)
	}
	// Indexed first, asked after: an id asked of an index still behind its block reads as unknown.
	latest, err := w.index.LatestBlock(ctx)
	if err != nil {
		return fmt.Errorf("%w: its newest block: %w", ErrTronscanUnanswered, err)
	}
	if latest <= block {
		return fmt.Errorf("%w: it has indexed block %d, the proof stands on %d", ErrTronscanBehind, latest, block)
	}
	for _, txID := range txIDs {
		known, err := w.index.TransactionKnown(ctx, txID)
		if err != nil {
			return fmt.Errorf("%w: transaction %s: %w", ErrTronscanUnanswered, txID, err)
		}
		if known {
			return fmt.Errorf("%w: %s", ErrTronscanHoldsTheSend, txID)
		}
	}
	return nil
}
