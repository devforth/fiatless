package scan

import (
	"context"
	"sync"

	"fiatless/pkg/httpclient"
)

// PrefetchSource wraps a Source so the blocks the scanner will ask for next
// are already in flight while it commits the current one. The live scanner
// asks for one block at a time and pays two round trips to a remote node per
// block; on Nile (2026-09-15) that was 1.6 blocks/s against a limiter that
// allowed five, so an 11-hour sleep took 5 hours to recover. The wrapper
// changes when requests are made, never what is served: every block still
// comes from the inner source, under the inner client's own rate limiter.
//
// Continuity is the scanner's: it checks each block's parent hash and rewinds
// on a mismatch. A rewind reaches this wrapper as a request at or behind the
// last position served, and that drops everything prefetched, because a
// block fetched before a reorg is exactly the block a rewind must not see. A
// block prefetched just before a reorg can still be committed if its parent
// is the block the scanner holds; the next fresh fetch then reveals the fork
// and the ordinary rewind orphans it, so a prefetch deepens an apparent reorg
// by at most depth blocks and never hides one.
//
// Nothing past the last observed head is requested (the node would answer
// "no such block" for every one), and a failed prefetch is never served: the
// scanner's own request fetches afresh, so a node hiccup costs one duplicate
// request and no failed cycle.
type PrefetchSource[O any] struct {
	inner Source[O]
	depth int

	mu       sync.Mutex
	inFlight map[uint64]*prefetchResult[O]
	last     uint64
	served   bool
	head     uint64
	cancel   context.CancelFunc
	// generation is the context the current prefetches run under; a flush
	// cancels it so an abandoned fetch does not outlive the rewind.
	generation context.Context
}

type prefetchResult[O any] struct {
	block BlockEnvelope[O]
	err   error
	done  chan struct{}
}

// NewPrefetchSource wraps inner with a look-ahead of depth blocks. A depth of
// zero or less disables the prefetch: every call delegates.
func NewPrefetchSource[O any](inner Source[O], depth int) *PrefetchSource[O] {
	return &PrefetchSource[O]{inner: inner, depth: depth, inFlight: map[uint64]*prefetchResult[O]{}}
}

func (p *PrefetchSource[O]) Heads(ctx context.Context) (Heads, error) {
	heads, err := p.inner.Heads(ctx)
	if err == nil {
		p.mu.Lock()
		p.head = heads.Observed.Position
		p.mu.Unlock()
	}
	return heads, err
}

// Header is never prefetched: the scanner reads headers only while walking
// back through a reorg, when nothing prefetched may be trusted.
func (p *PrefetchSource[O]) Header(ctx context.Context, position uint64) (BlockHeader, error) {
	return p.inner.Header(ctx, position)
}

func (p *PrefetchSource[O]) Block(ctx context.Context, position uint64) (BlockEnvelope[O], error) {
	if p.depth <= 0 {
		return p.inner.Block(ctx, position)
	}
	p.mu.Lock()
	if p.served && position <= p.last {
		p.flushLocked()
	}
	pending := p.inFlight[position]
	p.mu.Unlock()

	var block BlockEnvelope[O]
	var err error
	if pending != nil {
		select {
		case <-pending.done:
			block, err = pending.block, pending.err
		case <-ctx.Done():
			return BlockEnvelope[O]{}, ctx.Err()
		}
	}
	if pending == nil || err != nil {
		block, err = p.inner.Block(ctx, position)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	// A served block is served once.
	delete(p.inFlight, position)
	if err != nil {
		return BlockEnvelope[O]{}, err
	}
	p.last, p.served = position, true
	p.scheduleLocked(ctx, position)
	return block, nil
}

// scheduleLocked puts the depth positions after served in flight, skipping
// those already there, and forgets anything behind the cursor.
func (p *PrefetchSource[O]) scheduleLocked(ctx context.Context, served uint64) {
	for position := range p.inFlight {
		if position <= served {
			delete(p.inFlight, position)
		}
	}
	if p.generation == nil {
		// Background priority: the prefetch shares the node's limiter with the
		// scanner's own reads and must not queue ahead of them.
		p.generation, p.cancel = context.WithCancel(
			httpclient.WithBackgroundPriority(context.WithoutCancel(ctx)))
	}
	for position := served + 1; position <= served+uint64(p.depth); position++ {
		if p.head > 0 && position > p.head {
			break
		}
		if _, already := p.inFlight[position]; already {
			continue
		}
		result := &prefetchResult[O]{done: make(chan struct{})}
		p.inFlight[position] = result
		go func(generation context.Context, position uint64) {
			result.block, result.err = p.inner.Block(generation, position)
			close(result.done)
		}(p.generation, position)
	}
}

// flushLocked drops every prefetched or in-flight block: the scanner moved
// backwards, so the chain is not what those fetches saw.
func (p *PrefetchSource[O]) flushLocked() {
	if p.cancel != nil {
		p.cancel()
	}
	p.generation, p.cancel = nil, nil
	p.inFlight = map[uint64]*prefetchResult[O]{}
	p.served = false
}
