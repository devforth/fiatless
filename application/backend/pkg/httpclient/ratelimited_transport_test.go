package httpclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func okResponse(req *http.Request) *http.Response {
	return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader("")), Request: req}
}

func namedRequest(t *testing.T, ctx context.Context, name string) *http.Request {
	t.Helper()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.invalid/", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("X-Test-Name", name)
	return req
}

// The scanner's prefetch keeps several block reads in flight under the same
// limiter as the scanner's own head read. Admitted first come first served,
// the head read waited behind every one of them: 3-4 seconds per step on
// Sepolia (2026-09-15), most of the drain's budget. Background requests take
// the limiter one at a time, so a foreground request is queued behind at
// most one of them.
func TestAForegroundRequestQueuesBehindAtMostOneBackgroundRequest(t *testing.T) {
	var mu sync.Mutex
	var order []string
	transport := NewRateLimitedTransport(10, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		order = append(order, req.Header.Get("X-Test-Name"))
		mu.Unlock()
		return okResponse(req), nil
	}))

	var entered, finished sync.WaitGroup
	for i := 0; i < 6; i++ {
		entered.Add(1)
		finished.Add(1)
		go func(i int) {
			defer finished.Done()
			req := namedRequest(t, WithBackgroundPriority(context.Background()), fmt.Sprintf("background-%d", i))
			entered.Done()
			if _, err := transport.RoundTrip(req); err != nil {
				t.Error(err)
			}
		}(i)
	}
	entered.Wait()
	// Every background request is at the limiter before the foreground one
	// arrives; the token interval is 100ms, so 20ms is well inside it.
	time.Sleep(20 * time.Millisecond)

	if _, err := transport.RoundTrip(namedRequest(t, context.Background(), "foreground")); err != nil {
		t.Fatal(err)
	}
	finished.Wait()

	rank := slices.Index(order, "foreground")
	if rank < 0 || rank > 2 {
		t.Fatalf("the foreground request was served %dth: %v", rank+1, order)
	}
}

// rate.Limiter.Wait refuses at once when the queue ahead of a request is
// longer than its context's deadline, and the scanner read that refusal as a
// node failure at the end of every drain. A request now waits for its
// deadline like any other slow request, and the token it reserved goes back.
func TestARequestThatCannotBeServedBeforeItsDeadlineWaitsForIt(t *testing.T) {
	transport := NewRateLimitedTransport(1, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return okResponse(req), nil
	}))
	started := time.Now()
	if _, err := transport.RoundTrip(namedRequest(t, context.Background(), "burst")); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	_, err := transport.RoundTrip(namedRequest(t, ctx, "short-deadline"))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short-deadline error = %v", err)
	}
	if elapsed := time.Since(started); elapsed < 30*time.Millisecond {
		t.Fatalf("refused at once after %s instead of waiting for the deadline", elapsed)
	}

	// The abandoned reservation's token is back: the next request is served a
	// second after the burst, not two.
	if _, err := transport.RoundTrip(namedRequest(t, context.Background(), "next")); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("the abandoned reservation kept its token: next request served after %s", elapsed)
	}
}
