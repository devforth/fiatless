package scan

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// Each prefetched block is a rate-limited request, and a block fetched before a reorg deepens it.
const MaximumPrefetchDepth = 64

// Transactions plus effects one prefetched block may hold, some 32 MB decoded; a larger block is read by its
// own step, so depth blocks of an attacker's largest never sit in memory together.
const prefetchBudget = 1 << 14

// Bytes of whole answers all prefetched reads may hold at once, split evenly between them: a block whose
// answers pass its share is read by its own step. Count alone would hold depth answers at the client's ceiling.
const prefetchBytes = 64 << 20

var errOverPrefetchBudget = errors.New("block holds more than a prefetch keeps")

// A block read and decoded: only what carries events is kept, never its observations.
type decodedBlock struct {
	header       BlockHeader
	transactions []DecodedTransaction
	// The first transaction the decoder refused; reported once the block's identity was checked.
	decodeErr error
	revision  int64
}

// Keeps the next depth blocks read and decoded ahead of the scanner. It changes when blocks are read,
// never what is served: a rewind flushes everything, a block decoded under another revision is read
// again, and a block prefetched just before a reorg can deepen it by at most depth blocks, never hide it.
type prefetcher struct {
	read  func(ctx context.Context, position uint64, budget int) (decodedBlock, error)
	depth int

	mu       sync.Mutex
	inFlight map[uint64]*prefetchResult
	last     uint64
	served   bool
	head     uint64
	cancel   context.CancelFunc
	// A flush cancels it so an abandoned fetch cannot outlive the rewind.
	generation context.Context
}

type prefetchResult struct {
	block  decodedBlock
	err    error
	done   chan struct{}
	cancel context.CancelFunc
}

func newPrefetcher(
	read func(ctx context.Context, position uint64, budget int) (decodedBlock, error), depth int,
) *prefetcher {
	return &prefetcher{read: read, depth: depth, inFlight: map[uint64]*prefetchResult{}}
}

// Nothing past the observed head is fetched: at lag 0 those blocks do not exist yet.
func (p *prefetcher) setHead(head uint64) {
	p.mu.Lock()
	p.head = head
	p.mu.Unlock()
}

func (p *prefetcher) get(ctx context.Context, position uint64, revision int64) (decodedBlock, error) {
	p.mu.Lock()
	if p.served && position <= p.last {
		p.flushLocked()
	}
	pending := p.inFlight[position]
	p.mu.Unlock()

	var block decodedBlock
	var err error
	if pending != nil {
		select {
		case <-pending.done:
			block, err = pending.block, pending.err
		case <-ctx.Done():
			// Abandoned, never awaited again: a hung prefetch must not hold the line past this step.
			p.mu.Lock()
			if p.inFlight[position] == pending {
				delete(p.inFlight, position)
			}
			p.mu.Unlock()
			pending.cancel()
			return decodedBlock{}, ctx.Err()
		}
	}
	// A failed prefetch, one past the budget, or one decoded before an adoption is read afresh.
	if pending == nil || err != nil || block.revision != revision {
		block, err = p.read(ctx, position, 0)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.inFlight, position)
	if err != nil {
		return decodedBlock{}, err
	}
	p.last, p.served = position, true
	p.scheduleLocked(ctx, position)
	return block, nil
}

func (p *prefetcher) scheduleLocked(ctx context.Context, served uint64) {
	for position, stale := range p.inFlight {
		if position <= served {
			stale.cancel()
			delete(p.inFlight, position)
		}
	}
	if p.generation == nil {
		// Background priority: prefetches share the node's limiter and must not queue ahead of the scanner.
		p.generation, p.cancel = context.WithCancel(
			httpclient.WithBackgroundPriority(context.WithoutCancel(ctx)))
	}
	for position := served + 1; position <= served+uint64(p.depth); position++ { //nolint:gosec // G115: NewScanner held depth to 1..64
		if p.head > 0 && position > p.head {
			break
		}
		if _, already := p.inFlight[position]; already {
			continue
		}
		fetch, cancel := context.WithCancel(p.generation)
		fetch = httpclient.WithReadBudget(fetch, prefetchBytes/int64(p.depth))
		result := &prefetchResult{done: make(chan struct{}), cancel: cancel}
		p.inFlight[position] = result
		go func(position uint64) {
			defer cancel()
			defer close(result.done)
			// A decoder's panic on a node's answer fails this read, not the process: get reads the block again on
			// the task's own goroutine, whose recover reports it as the task's error.
			defer func() {
				if recovered := recover(); recovered != nil {
					result.block, result.err = decodedBlock{}, fmt.Errorf("read block %d ahead panicked: %v",
						position, recovered)
				}
			}()
			result.block, result.err = p.read(fetch, position, prefetchBudget)
		}(position)
	}
}

func (p *prefetcher) flushLocked() {
	if p.cancel != nil {
		p.cancel()
	}
	p.generation, p.cancel = nil, nil
	p.inFlight = map[uint64]*prefetchResult{}
	p.served = false
}
