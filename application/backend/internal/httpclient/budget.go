package httpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync/atomic"
)

// ErrOverReadBudget refuses a read that would hold more whole answers than it was given; the answer may be valid.
var ErrOverReadBudget = errors.New("the read holds more than its byte budget")

// ReadBudget is how many bytes of whole answers one read may hold, counted as they arrive.
type ReadBudget struct{ remaining atomic.Int64 }

type readBudgetKey struct{}

func WithReadBudget(ctx context.Context, bytes int64) context.Context {
	budget := &ReadBudget{}
	budget.remaining.Store(bytes)
	return context.WithValue(ctx, readBudgetKey{}, budget)
}

// Unbudgeted marks a call read a value at a time: it holds no whole answer.
func Unbudgeted(ctx context.Context) context.Context {
	return context.WithValue(ctx, readBudgetKey{}, (*ReadBudget)(nil))
}

// Streamed reports a call Unbudgeted marked: its answer is read a value at a time, so no whole-answer limit applies.
func Streamed(ctx context.Context) bool {
	budget, marked := ctx.Value(readBudgetKey{}).(*ReadBudget)
	return marked && budget == nil
}

// ReadBudgetOf is ctx's budget, or nil when its reads are not counted.
func ReadBudgetOf(ctx context.Context) *ReadBudget {
	budget, _ := ctx.Value(readBudgetKey{}).(*ReadBudget)
	return budget
}

func (b *ReadBudget) Remaining() int64 { return max(b.remaining.Load(), 0) }

// Take counts n bytes, or refuses them, counting nothing, once they pass what is left.
func (b *ReadBudget) Take(n int64) error {
	if left := b.remaining.Add(-n); left < 0 {
		b.remaining.Add(n)
		return fmt.Errorf("%w (%d bytes past it)", ErrOverReadBudget, -left)
	}
	return nil
}

type budgetedBody struct {
	io.ReadCloser
	budget *ReadBudget
	// The refused bytes are gone, so no later read may pass as the answer's next.
	refused error
}

func (b *budgetedBody) Read(p []byte) (int, error) {
	if b.refused != nil {
		return 0, b.refused
	}
	n, err := b.ReadCloser.Read(p)
	if n > 0 {
		if b.refused = b.budget.Take(int64(n)); b.refused != nil {
			return 0, b.refused
		}
	}
	return n, err
}
