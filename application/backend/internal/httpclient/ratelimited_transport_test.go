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

// The call's error, its response's body closed: these tests read only whether a call failed.
func closed(response *http.Response, err error) error {
	if response != nil {
		response.Body.Close()
	}
	return err
}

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

func TestAForegroundRequestGoesBeforeTheWaitingBackgroundOnes(t *testing.T) {
	var mu sync.Mutex
	var order []string
	transport := NewRateLimitedTransport(10, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		mu.Lock()
		order = append(order, req.Header.Get("X-Test-Name"))
		mu.Unlock()
		return okResponse(req), nil
	}))

	var entered, finished sync.WaitGroup
	for i := range 12 {
		entered.Add(1)
		finished.Add(1)
		go func(i int) {
			defer finished.Done()
			req := namedRequest(t, WithBackgroundPriority(context.Background()), fmt.Sprintf("background-%d", i))
			entered.Done()
			if err := closed(transport.RoundTrip(req)); err != nil {
				t.Error(err)
			}
		}(i)
	}
	entered.Wait()
	// Every background request is at the limiter first; a slow host may serve several of them meanwhile.
	time.Sleep(20 * time.Millisecond)

	if err := closed(transport.RoundTrip(namedRequest(t, context.Background(), "foreground"))); err != nil {
		t.Fatal(err)
	}
	finished.Wait()

	// Never behind all of them; that it waits behind one alone is AwaitToken's own test.
	if rank := slices.Index(order, "foreground"); rank < 0 || rank == len(order)-1 {
		t.Fatalf("the foreground request was served last: %v", order)
	}
}

func TestARequestThatCannotBeServedBeforeItsDeadlineWaitsForIt(t *testing.T) {
	transport := NewRateLimitedTransport(1, roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return okResponse(req), nil
	}))
	started := time.Now()
	if err := closed(transport.RoundTrip(namedRequest(t, context.Background(), "burst"))); err != nil {
		t.Fatal(err)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel()
	err := closed(transport.RoundTrip(namedRequest(t, ctx, "short-deadline")))
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("short-deadline error = %v", err)
	}
	if elapsed := time.Since(started); elapsed < 30*time.Millisecond {
		t.Fatalf("refused at once after %s instead of waiting for the deadline", elapsed)
	}

	// The abandoned reservation's token is back: the next request is served one second after the burst, not two.
	if err := closed(transport.RoundTrip(namedRequest(t, context.Background(), "next"))); err != nil {
		t.Fatal(err)
	}
	if elapsed := time.Since(started); elapsed > 1500*time.Millisecond {
		t.Fatalf("the abandoned reservation kept its token: next request served after %s", elapsed)
	}
}
