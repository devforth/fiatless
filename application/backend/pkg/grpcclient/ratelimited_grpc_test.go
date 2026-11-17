package grpcclient

import (
	"context"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"fiatless/pkg/httpclient"

	"google.golang.org/grpc"
)

// DES-176's class on Tron: the live scanner's head read shares this limiter with its 8-deep prefetch, and waits
// behind at most one prefetch for its token, never behind all of them.
func TestTheScannersOwnCallTakesATokenAheadOfThePrefetches(t *testing.T) {
	var mu sync.Mutex
	var order []string
	intercept := NewRateLimitedInterceptor(10).UnaryClientInterceptor()
	call := func(ctx context.Context, name string) error {
		return intercept(ctx, name, nil, nil, nil,
			func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
				mu.Lock()
				order = append(order, name)
				mu.Unlock()
				return nil
			})
	}
	var entered, finished sync.WaitGroup
	for index := range 6 {
		entered.Add(1)
		finished.Add(1)
		go func() {
			defer finished.Done()
			entered.Done()
			if err := call(httpclient.WithBackgroundPriority(context.Background()),
				"prefetch-"+strconv.Itoa(index)); err != nil {
				t.Error(err)
			}
		}()
	}
	entered.Wait()
	// Every prefetch is at the limiter first; well inside the 100 ms token interval.
	time.Sleep(20 * time.Millisecond)
	if err := call(context.Background(), "step"); err != nil {
		t.Fatal(err)
	}
	finished.Wait()
	mu.Lock()
	defer mu.Unlock()
	if rank := slices.Index(order, "step"); rank < 0 || rank > 2 {
		t.Fatalf("the step's call was served %dth: %v", rank+1, order)
	}
}
