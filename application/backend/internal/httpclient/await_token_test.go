package httpclient

import (
	"context"
	"math"
	"sync"
	"testing"
	"time"

	"golang.org/x/time/rate"
)

// A foreground call waits behind at most one background call. Read from the limiter itself, whose next token is an hour
// away: each call that waits has taken one token ahead, so no slow host changes the count.
func TestAtMostOneBackgroundCallWaitsAheadOfAForegroundOne(t *testing.T) {
	limiter := rate.NewLimiter(rate.Every(time.Hour), 1)
	limiter.Allow()
	ctx, cancel := context.WithCancel(t.Context())
	var background sync.Mutex
	var calls sync.WaitGroup
	defer calls.Wait()
	defer cancel()
	waiting := func(want int) {
		t.Helper()
		for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(time.Millisecond) {
			got := -int(math.Round(limiter.Tokens()))
			if got == want {
				return
			}
			if got > want || time.Now().After(deadline) {
				t.Fatalf("%d calls wait at the limiter, want %d", got, want)
			}
		}
	}
	var started sync.WaitGroup
	for range 6 {
		started.Add(1)
		calls.Go(func() {
			started.Done()
			_ = AwaitToken(WithBackgroundPriority(ctx), limiter, &background)
		})
	}
	started.Wait()
	waiting(1)
	time.Sleep(50 * time.Millisecond) // for the other five to come to the limiter
	waiting(1)
	calls.Go(func() { _ = AwaitToken(ctx, limiter, &background) })
	waiting(2)
}
