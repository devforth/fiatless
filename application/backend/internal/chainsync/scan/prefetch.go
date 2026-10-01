package scan

import (
	"context"
	"sync"

	"fiatless/pkg/httpclient"
)

// Changes when blocks are fetched, never what is served. A rewind flushes everything; a block
// prefetched just before a reorg can deepen it by at most depth blocks, never hide it.
type PrefetchSource[O any] struct {
	inner Source[O]
	depth int

	mu       sync.Mutex
	inFlight map[uint64]*prefetchResult[O]
	last     uint64
	served   bool
	head     uint64
	cancel   context.CancelFunc
	// A flush cancels it so an abandoned fetch cannot outlive the rewind.
	generation context.Context
}

type prefetchResult[O any] struct {
	block  BlockEnvelope[O]
	err    error
	done   chan struct{}
	cancel context.CancelFunc
}

// depth <= 0 disables the prefetch.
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

// Never prefetched: headers are read only while walking back through a reorg.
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
			// Abandoned, never awaited again: a hung prefetch must not hold the line past this step.
			p.mu.Lock()
			if p.inFlight[position] == pending {
				delete(p.inFlight, position)
			}
			p.mu.Unlock()
			pending.cancel()
			return BlockEnvelope[O]{}, ctx.Err()
		}
	}
	if pending == nil || err != nil {
		block, err = p.inner.Block(ctx, position)
	}

	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.inFlight, position)
	if err != nil {
		return BlockEnvelope[O]{}, err
	}
	p.last, p.served = position, true
	p.scheduleLocked(ctx, position)
	return block, nil
}

func (p *PrefetchSource[O]) scheduleLocked(ctx context.Context, served uint64) {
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
	for position := served + 1; position <= served+uint64(p.depth); position++ {
		if p.head > 0 && position > p.head {
			break
		}
		if _, already := p.inFlight[position]; already {
			continue
		}
		fetch, cancel := context.WithCancel(p.generation)
		result := &prefetchResult[O]{done: make(chan struct{}), cancel: cancel}
		p.inFlight[position] = result
		go func(position uint64) {
			defer cancel()
			result.block, result.err = p.inner.Block(fetch, position)
			close(result.done)
		}(position)
	}
}

func (p *PrefetchSource[O]) flushLocked() {
	if p.cancel != nil {
		p.cancel()
	}
	p.generation, p.cancel = nil, nil
	p.inFlight = map[uint64]*prefetchResult[O]{}
	p.served = false
}
