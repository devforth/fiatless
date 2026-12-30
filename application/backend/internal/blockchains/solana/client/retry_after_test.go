package client

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"
)

// The public devnet node caps getBlock at 6 per 10 s and answers past it with a 429 and
// Retry-After: 10. A retry inside that pause is refused again and counts against the cap.
func TestTheNodesRetryAfterHoldsEveryCallOfTheClient(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var calls []time.Time
	var refuse atomic.Bool
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		calls = append(calls, time.Now())
		mu.Unlock()
		if refuse.Swap(false) {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":7}`))
	}))
	t.Cleanup(node.Close)
	client := NewRPC(node.URL, 0)
	seen := func() []time.Time {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(calls)
	}

	refuse.Store(true)
	var slot uint64
	if err := client.RPCCallForInto(context.Background(), &slot, "getSlot", nil); err != nil || slot != 7 {
		t.Fatalf("a 429 with Retry-After: 1, then an answer: slot %d, %v", slot, err)
	}
	if asked := seen(); len(asked) != 2 || asked[1].Sub(asked[0]) < time.Second {
		t.Fatalf("calls at %v; want the retry a second after the refusal", asked)
	}

	// A prefetch refused starts the pause and returns; nothing more is sent while it runs.
	refuse.Store(true)
	prefetch := httpclient.WithBackgroundPriority(context.Background())
	if err := client.RPCCallForInto(prefetch, &slot, "getSlot", nil); !Refused(err) {
		t.Fatalf("a prefetch refused with a 429: %v", err)
	}
	for name, ctx := range map[string]context.Context{
		"a prefetch": prefetch, "a call due before the pause ends": deadlineIn(t, 300*time.Millisecond),
	} {
		started := time.Now()
		err := client.RPCCallForInto(ctx, &slot, "getSlot", nil)
		if !errors.Is(err, ErrNodeAskedToWait) || !Refused(err) || time.Since(started) > 100*time.Millisecond {
			t.Fatalf("%s during the pause: %v after %s; want ErrNodeAskedToWait at once", name, err,
				time.Since(started))
		}
	}
	if asked := seen(); len(asked) != 3 {
		t.Fatalf("the node saw %d calls; want the prefetch's refused one alone during the pause", len(asked)-2)
	}
}

// Providers cap getBlock per method, and its 429's Retry-After stopped the head reads too, so the
// scanner could not even see how far behind it was. getBlock's pause holds getBlock alone, another method's the
// others alone, and each group keeps its own rate.
func TestAGetBlockRetryAfterHoldsGetBlockAlone(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	calls := map[string]int{}
	refusing := map[string]bool{}
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var asked struct{ Method string }
		_ = json.NewDecoder(request.Body).Decode(&asked)
		mu.Lock()
		calls[asked.Method]++
		refuse := refusing[asked.Method]
		refusing[asked.Method] = false
		mu.Unlock()
		if refuse {
			w.Header().Set("Retry-After", "10")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":7}`))
	}))
	t.Cleanup(node.Close)
	prefetch := httpclient.WithBackgroundPriority(context.Background())
	for refused, other := range map[string]string{"getBlock": "getLatestBlockhash", "getLatestBlockhash": "getBlock"} {
		client := NewRPC(node.URL, 20)
		call := func(method string) error {
			var answer uint64
			return client.RPCCallForInto(prefetch, &answer, method, nil)
		}
		mu.Lock()
		refusing[refused] = true
		mu.Unlock()
		if err := call(refused); !Refused(err) {
			t.Fatalf("%s refused with Retry-After: 10: %v", refused, err)
		}
		if err := call(refused); !errors.Is(err, ErrNodeAskedToWait) {
			t.Fatalf("%s during its own pause: %v, want it held", refused, err)
		}
		started := time.Now()
		for range 4 {
			if err := call(other); err != nil {
				t.Fatalf("%s during %s's pause: %v, want it answered", other, refused, err)
			}
		}
		// Four at 20 a second each side: about 150 ms, never the other side's pause.
		if took := time.Since(started); took < 100*time.Millisecond || took > 2*time.Second {
			t.Fatalf("four %s calls took %s, want their own rate", other, took)
		}
	}
	mu.Lock()
	defer mu.Unlock()
	if calls["getBlock"] != 5 || calls["getLatestBlockhash"] != 5 {
		t.Fatalf("the node saw %v, want each method's refused call and four answered", calls)
	}
}

func deadlineIn(t *testing.T, after time.Duration) context.Context {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), after)
	t.Cleanup(cancel)
	return ctx
}

// Seconds or an HTTP date, capped: a broken proxy's day-long pause would stop the lane for a day.
func TestARetryAfterIsReadAsSecondsOrADateAndCapped(t *testing.T) {
	t.Parallel()
	now := time.Date(2026, 11, 17, 2, 7, 51, 0, time.UTC)
	for value, want := range map[string]time.Duration{
		"10": 10 * time.Second, " 10 ": 10 * time.Second, "0": 0, "-3": 0, "soon": 0, "": 0,
		"86400": maximumRetryAfter, "9223372036854775807": maximumRetryAfter,
		now.Add(90 * time.Second).Format(http.TimeFormat): 90 * time.Second,
		now.Add(-time.Minute).Format(http.TimeFormat):     0,
		now.Add(48 * time.Hour).Format(http.TimeFormat):   maximumRetryAfter,
	} {
		if got := retryAfter(value, now); got != want {
			t.Errorf("Retry-After %q = %s, want %s", value, got, want)
		}
	}
}

// A refused prefetch is a miss: the scanner's step reads the block itself, so it is never asked again.
func TestARefusedPrefetchIsNotRetried(t *testing.T) {
	t.Parallel()
	var calls atomic.Int32
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(node.Close)
	var slot uint64
	err := NewRPC(node.URL, 0).RPCCallForInto(httpclient.WithBackgroundPriority(context.Background()), &slot,
		"getSlot", nil)
	if !Refused(err) || calls.Load() != 1 {
		t.Fatalf("a prefetch refused with a 429: %v after %d calls; want the refusal after one", err, calls.Load())
	}
}

// The scanner's own read waits behind at most one prefetch for its token, never behind all of them.
func TestTheScannersOwnReadTakesATokenAheadOfThePrefetches(t *testing.T) {
	t.Parallel()
	var mu sync.Mutex
	var order []string
	node := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		var asked struct{ Params []string }
		_ = json.NewDecoder(request.Body).Decode(&asked)
		mu.Lock()
		order = append(order, asked.Params...)
		mu.Unlock()
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":1}`))
	}))
	t.Cleanup(node.Close)
	client := NewRPC(node.URL, 10)

	var entered, finished sync.WaitGroup
	for index := range 6 {
		entered.Add(1)
		finished.Go(func() {
			entered.Done()
			var slot uint64
			if err := client.RPCCallForInto(httpclient.WithBackgroundPriority(context.Background()), &slot, "getSlot",
				[]any{"prefetch-" + strconv.Itoa(index)}); err != nil {
				t.Error(err)
			}
		})
	}
	entered.Wait()
	// Every prefetch is at the limiter first; a slow host may serve several of them meanwhile.
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	served := len(order)
	mu.Unlock()
	var slot uint64
	if err := client.RPCCallForInto(context.Background(), &slot, "getSlot", []any{"step"}); err != nil {
		t.Fatal(err)
	}
	finished.Wait()
	mu.Lock()
	defer mu.Unlock()
	// Behind the one that waits, and one more that may be on its way to the node.
	if rank := slices.Index(order, "step"); rank < 0 || rank > served+2 {
		t.Fatalf("the step's read was served %dth, %d were before it came: %v", rank+1, served, order)
	}
}
