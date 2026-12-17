package tasks

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

type movedKey struct{}

// A burst's memo: what its runs learned once, such as the networks whose node answered as itself; a failed run ends the
// burst, so the next asks again.
type burstKey struct{}

// A step marks its run's context when it moved an item out of its stage, so the lane runs again at once.
func MarkMoved(ctx context.Context) {
	if moved, ok := ctx.Value(movedKey{}).(*atomic.Bool); ok {
		moved.Store(true)
	}
}

// The memo of the burst ctx runs in; nil outside one.
func BurstMemo(ctx context.Context) *sync.Map {
	memo, _ := ctx.Value(burstKey{}).(*sync.Map)
	return memo
}

// The bursts' clock; a test sets its own, so a burst's length is not the host's load.
var BurstNow = time.Now

// One item a run: a run that moved one runs again at once while the burst is younger than budget (0: no limit).
func Burst(task Task, budget time.Duration) Task {
	var moved atomic.Bool
	var began atomic.Int64
	var memo atomic.Pointer[sync.Map]
	step := task.Do
	task.Do = func(ctx context.Context) error {
		if began.CompareAndSwap(0, BurstNow().UnixNano()) {
			memo.Store(new(sync.Map))
		}
		moved.Store(false)
		succeeded := false
		// A failed or panicking run ends the burst whatever it marked; the runner recovers a panic and asks Again.
		defer func() {
			if !succeeded {
				moved.Store(false)
			}
		}()
		// Background: the scanner's requests take the node's limiter ahead of a burst's.
		run := context.WithValue(httpclient.WithBackgroundPriority(ctx), movedKey{}, &moved)
		err := step(context.WithValue(run, burstKey{}, memo.Load()))
		succeeded = err == nil
		return err
	}
	task.Again = func() bool {
		if moved.Load() && (budget <= 0 || BurstNow().Sub(time.Unix(0, began.Load())) < budget) {
			return true
		}
		began.Store(0)
		return false
	}
	// Asked after a failed run too, only to end the burst there.
	task.AgainAfterFailure = true
	return task
}
