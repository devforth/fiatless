package grpc

import (
	"context"
	"net"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	api_tronpb "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core_tronpb "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/status"
)

type headNode struct {
	api_tronpb.UnimplementedWalletServer
	// While set, a call waits for its caller to give up: a node that answers pings and no call.
	stalled *atomic.Bool
}

func (n headNode) GetNowBlock2(ctx context.Context, _ *api_tronpb.EmptyMessage) (*api_tronpb.BlockExtention, error) {
	if n.stalled != nil && n.stalled.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return &api_tronpb.BlockExtention{BlockHeader: &core_tronpb.BlockHeader{
		RawData: &core_tronpb.BlockHeaderRaw{Number: 71_248_822},
	}}, nil
}

// java-tron's grpc-java policy: a ping sooner than 5 minutes after the last, with nothing sent between, is a strike.
func tronNode(t *testing.T, stalled *atomic.Bool) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.KeepaliveEnforcementPolicy(keepalive.EnforcementPolicy{MinTime: 5 * time.Minute}))
	api_tronpb.RegisterWalletServer(server, headNode{stalled: stalled})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String()
}

func headReader(t *testing.T, address string) func(context.Context) error {
	t.Helper()
	client, err := NewTronClient(address, 0, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	return func(ctx context.Context) error {
		_, err := client.CanonicalNowBlock(ctx)
		return err
	}
}

// The scanner, payouts and sweeps all call the node through this client.
func TestATronNodeConnectionThatStopsAnsweringIsReplacedWithinTheBound(t *testing.T) {
	t.Parallel()
	proxy := testutil.NewBlackhole(t, tronNode(t, nil))
	proxy.RequireRecovery(t, 2*time.Second, headReader(t, proxy.Addr))
}

// Each call after a quiet spell pings; a server that answers in between counts no strike, so the channel stays.
func TestATronChannelQuietBetweenCallsKeepsItsConnection(t *testing.T) {
	testutil.Budget(t)
	t.Parallel()
	proxy := testutil.NewBlackhole(t, tronNode(t, nil))
	call := headReader(t, proxy.Addr)
	for i := range 3 {
		if i > 0 {
			time.Sleep(16 * time.Second)
		}
		if err := call(t.Context()); err != nil {
			t.Fatalf("call %d: %v", i+1, err)
		}
	}
	if proxy.Dials() != 1 {
		t.Fatalf("3 calls with quiet spells between them dialled %d connections, want 1", proxy.Dials())
	}
}

type slowNode struct {
	api_tronpb.UnimplementedWalletServer
}

func (slowNode) GetNowBlock2(context.Context, *api_tronpb.EmptyMessage) (*api_tronpb.BlockExtention, error) {
	time.Sleep(100 * time.Millisecond)
	return &api_tronpb.BlockExtention{}, nil
}

type acceptCounter struct {
	net.Listener
	accepted atomic.Int64
}

func (l *acceptCounter) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err == nil {
		l.accepted.Add(1)
	}
	return conn, err
}

// Not parallel: it counts goroutines. Each connection end replaces the ClientConn under calls still in flight.
func TestATronChannelRotatedByItsNodeFailsNoCallAndLeavesNoClientConnOpen(t *testing.T) {
	baseline := runtime.NumGoroutine()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	counted := &acceptCounter{Listener: listener}
	server := grpc.NewServer(grpc.KeepaliveParams(keepalive.ServerParameters{
		MaxConnectionAge: 300 * time.Millisecond, MaxConnectionAgeGrace: 5 * time.Second,
	}))
	api_tronpb.RegisterWalletServer(server, slowNode{})
	go func() { _ = server.Serve(counted) }()
	t.Cleanup(server.Stop)
	client, err := NewTronClient(listener.Addr().String(), 0, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	var calls, failed atomic.Int64
	var callers sync.WaitGroup
	end := time.Now().Add(3 * time.Second)
	for range 4 {
		callers.Go(func() {
			for time.Now().Before(end) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				if _, err := client.CanonicalNowBlock(ctx); err != nil {
					failed.Add(1)
					t.Errorf("a call across the node's rotation failed: %v", err)
				}
				cancel()
				calls.Add(1)
			}
		})
	}
	callers.Wait()
	// Each connection ends while no call is open, so the ClientConn it leaves is idle when replaced.
	for range 5 {
		time.Sleep(400 * time.Millisecond)
		if _, err := client.CanonicalNowBlock(t.Context()); err != nil {
			t.Fatalf("a call after the node rotated an idle connection: %v", err)
		}
		calls.Add(1)
	}
	if counted.accepted.Load() < 4 {
		t.Fatalf("%d calls over %d connections: the node never rotated", calls.Load(), counted.accepted.Load())
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	accepted := counted.accepted.Load()
	for range 5 {
		if _, err := client.CanonicalNowBlock(t.Context()); status.Code(err) != codes.Canceled {
			t.Fatalf("a call after Close ended with %v, want Canceled: the client connection is closing", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	if counted.accepted.Load() != accepted {
		t.Fatal("a call after Close dialled the node again")
	}
	server.Stop()
	deadline := time.Now().Add(10 * time.Second)
	for runtime.NumGoroutine() > baseline+2 {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines after %d connections were closed, %d before: a ClientConn stayed open",
				runtime.NumGoroutine(), counted.accepted.Load(), baseline)
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Logf("%d calls over %d connections, %d failed", calls.Load(), counted.accepted.Load(), failed.Load())
}

// A connection that ends before it carries a call is grpc's to retry: its reconnect backoff paces the dials.
func TestATronNodeThatClosesEveryConnectionIsRedialledAtTheBackoff(t *testing.T) {
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	counted := &acceptCounter{Listener: listener}
	go func() {
		for {
			conn, err := counted.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()
	t.Cleanup(func() { _ = listener.Close() })
	call := headReader(t, listener.Addr().String())
	for range 20 {
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
		err := call(ctx)
		cancel()
		if status.Code(err) != codes.Unavailable {
			t.Fatalf("a call to a node that closes every connection ended with %v, want Unavailable", err)
		}
		time.Sleep(250 * time.Millisecond)
	}
	// The backoff starts at 1 s and grows 1.6 times, ±20 %: at most 4 dials in these 5 s.
	if dials := counted.accepted.Load(); dials > 5 {
		t.Fatalf("20 calls over 5 s dialled %d connections: each one closed rebuilt the channel", dials)
	}
}

// A hung node accepts and never answers: the first call waits out grpc's 20 s connect timeout, the next fail at once.
func TestATronNodeThatNeverAnswersFailsEveryCallAfterTheFirstAtOnce(t *testing.T) {
	testutil.Budget(t)
	t.Parallel()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	counted := &acceptCounter{Listener: listener}
	var mu sync.Mutex
	var held []net.Conn
	go func() {
		for {
			conn, err := counted.Accept()
			if err != nil {
				return
			}
			mu.Lock()
			held = append(held, conn)
			mu.Unlock()
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		mu.Lock()
		defer mu.Unlock()
		for _, conn := range held {
			_ = conn.Close()
		}
	})
	call := headReader(t, listener.Addr().String())
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	err = call(ctx)
	cancel()
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("the first call ended with %v, want Unavailable when its connection timed out", err)
	}
	for i := range 3 {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		started := time.Now()
		err := call(ctx)
		cancel()
		if took := time.Since(started); status.Code(err) != codes.Unavailable || took > time.Second {
			t.Fatalf("call %d ended with %v after %s, want Unavailable at once", i+2, err, took.Round(time.Millisecond))
		}
	}
	if dials := counted.accepted.Load(); dials > 2 {
		t.Fatalf("4 calls dialled %d connections: the timed-out connection rebuilt the channel", dials)
	}
}

// Call i waits for gates[i] when there is one.
type gatedNode struct {
	api_tronpb.UnimplementedWalletServer
	calls   atomic.Int64
	gates   []chan struct{}
	arrived chan struct{}
}

func (n *gatedNode) GetNowBlock2(ctx context.Context, _ *api_tronpb.EmptyMessage) (*api_tronpb.BlockExtention, error) {
	call := n.calls.Add(1) - 1
	n.arrived <- struct{}{}
	if call < int64(len(n.gates)) {
		select {
		case <-n.gates[call]:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return &api_tronpb.BlockExtention{}, nil
}

// Not parallel: it counts goroutines. The ClientConn a call is still open on is closed when that call returns.
func TestAReplacedTronClientConnServesTheCallStillOpenOnIt(t *testing.T) {
	baseline := runtime.NumGoroutine()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	counted := &acceptCounter{Listener: listener}
	node := &gatedNode{gates: []chan struct{}{make(chan struct{}), make(chan struct{})}, arrived: make(chan struct{}, 4)}
	server := grpc.NewServer(grpc.KeepaliveParams(keepalive.ServerParameters{
		MaxConnectionAge: 500 * time.Millisecond, MaxConnectionAgeGrace: time.Minute,
	}))
	api_tronpb.RegisterWalletServer(server, node)
	go func() { _ = server.Serve(counted) }()
	t.Cleanup(server.Stop)
	client, err := NewTronClient(listener.Addr().String(), 0, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	open := make(chan error, 2)
	call := func() { _, err := client.CanonicalNowBlock(ctx); open <- err }
	reached := func() {
		t.Helper()
		select {
		case <-node.arrived:
		case err := <-open:
			t.Fatalf("a call ended before it reached the node: %v", err)
		}
	}
	go call()
	reached()
	// The node's GOAWAY drains the first connection under that call; the next one opens a second connection.
	time.Sleep(time.Second)
	go call()
	reached()
	close(node.gates[0])
	if err := <-open; err != nil {
		t.Fatalf("the call on the draining connection: %v", err)
	}
	// The first connection has ended: this call goes to a fresh ClientConn while the second call is still open.
	time.Sleep(200 * time.Millisecond)
	if _, err := client.CanonicalNowBlock(ctx); err != nil {
		t.Fatal(err)
	}
	if counted.accepted.Load() != 3 {
		t.Fatalf("3 calls over %d connections, want 3: the ClientConn was not replaced", counted.accepted.Load())
	}
	close(node.gates[1])
	if err := <-open; err != nil {
		t.Fatalf("the call still open on the replaced ClientConn failed: %v", err)
	}
	if err := client.Close(); err != nil {
		t.Fatal(err)
	}
	server.Stop()
	deadline := time.Now().Add(10 * time.Second)
	for runtime.NumGoroutine() > baseline+2 {
		if time.Now().After(deadline) {
			t.Fatalf("%d goroutines after every connection was closed, %d before: the replaced ClientConn stayed open",
				runtime.NumGoroutine(), baseline)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// A stalled call draws GOAWAY too_many_pings, after which grpc-go doubles the keepalive time of the ClientConn.
func TestATronConnectionAfterTooManyPingsIsStillReplacedWithinTheBound(t *testing.T) {
	testutil.Budget(t)
	t.Parallel()
	stalled := &atomic.Bool{}
	proxy := testutil.NewBlackhole(t, tronNode(t, stalled))
	call := headReader(t, proxy.Addr)
	if err := call(t.Context()); err != nil {
		t.Fatal(err)
	}
	stalled.Store(true)
	ctx, cancel := context.WithTimeout(t.Context(), 90*time.Second)
	err := call(ctx)
	cancel()
	stalled.Store(false)
	if err == nil || !strings.Contains(err.Error(), "too_many_pings") {
		t.Fatalf("a call to a stalled node ended with %v, want the node's GOAWAY too_many_pings", err)
	}
	proxy.RequireRecovery(t, 2*time.Second, call)
}
