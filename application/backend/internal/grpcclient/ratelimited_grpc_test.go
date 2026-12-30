package grpcclient

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"google.golang.org/grpc"
)

// On Tron, the live scanner's head read shares this limiter with its 8-deep prefetch, and waits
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
		finished.Go(func() {
			entered.Done()
			if err := call(httpclient.WithBackgroundPriority(context.Background()),
				"prefetch-"+strconv.Itoa(index)); err != nil {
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
	if err := call(context.Background(), "step"); err != nil {
		t.Fatal(err)
	}
	finished.Wait()
	mu.Lock()
	defer mu.Unlock()
	if rank := slices.Index(order, "step"); rank < 0 || rank > served+1 {
		t.Fatalf("the step's call was served %dth, %d were before it came: %v", rank+1, served, order)
	}
}

// The Tron node's one client carries the scanner and its prefetch: a scanner call waits behind one prefetch call.
func TestAForegroundCallQueuesBehindAtMostOneBackgroundCall(t *testing.T) {
	var mu sync.Mutex
	var order []string
	intercept := NewRateLimitedInterceptor(10).UnaryClientInterceptor()
	call := func(ctx context.Context, name string) error {
		return intercept(ctx, "/protocol.Wallet/GetAccount", nil, nil, nil,
			func(context.Context, string, any, any, *grpc.ClientConn, ...grpc.CallOption) error {
				mu.Lock()
				order = append(order, name)
				mu.Unlock()
				return nil
			})
	}

	var entered, finished sync.WaitGroup
	for i := range 6 {
		entered.Add(1)
		finished.Go(func() {
			ctx := httpclient.WithBackgroundPriority(context.Background())
			entered.Done()
			if err := call(ctx, fmt.Sprintf("background-%d", i)); err != nil {
				t.Error(err)
			}
		})
	}
	entered.Wait()
	// Every background call is at the limiter first; a slow host may serve several of them meanwhile.
	time.Sleep(20 * time.Millisecond)
	mu.Lock()
	served := len(order)
	mu.Unlock()
	if err := call(context.Background(), "foreground"); err != nil {
		t.Fatal(err)
	}
	finished.Wait()
	if rank := slices.Index(order, "foreground"); rank < 0 || rank > served+1 {
		t.Fatalf("the foreground call was served %dth, %d were before it came: %v", rank+1, served, order)
	}
}
