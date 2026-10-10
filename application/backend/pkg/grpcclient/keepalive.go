package grpcclient

import (
	"context"
	"sync"
	"sync/atomic"
	"time"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/keepalive"
	"google.golang.org/grpc/stats"
	"google.golang.org/grpc/status"
)

// A call that hears nothing for 15 s pings; 10 s unanswered drops the connection. Idle ones never ping: servers refuse.
var keepaliveParams = grpc.WithKeepaliveParams(keepalive.ClientParameters{Time: 15 * time.Second, Timeout: 10 * time.Second})

// Every gRPC dial goes through this. After a GOAWAY too_many_pings grpc-go doubles a ClientConn's keepalive time for
// its whole life, so a ClientConn serves only until one of its connections ends and the next call opens a fresh one.
type Conn struct {
	target  string
	options []grpc.DialOption
	mu      sync.Mutex
	current *channel
	closed  bool
}

type channel struct {
	conn  *grpc.ClientConn
	calls int
	ended atomic.Bool
}

func NewClient(target string, options ...grpc.DialOption) (*Conn, error) {
	c := &Conn{target: target, options: append([]grpc.DialOption{keepaliveParams}, options...)}
	current, err := c.open()
	if err != nil {
		return nil, err
	}
	c.current = current
	return c, nil
}

func (c *Conn) open() (*channel, error) {
	opened := &channel{}
	conn, err := grpc.NewClient(c.target, append(c.options, grpc.WithStatsHandler(opened))...)
	if err != nil {
		return nil, err
	}
	opened.conn = conn
	return opened, nil
}

func (c *Conn) Invoke(ctx context.Context, method string, args, reply any, opts ...grpc.CallOption) error {
	used := c.acquire()
	defer c.release(used)
	return used.conn.Invoke(ctx, method, args, reply, opts...)
}

// Every service the app calls is unary.
func (c *Conn) NewStream(context.Context, *grpc.StreamDesc, string, ...grpc.CallOption) (grpc.ClientStream, error) {
	return nil, status.Error(codes.Unimplemented, "grpcclient: streaming calls are not supported")
}

func (c *Conn) acquire() *channel {
	c.mu.Lock()
	defer c.mu.Unlock()
	if !c.closed && c.current.ended.Load() {
		if fresh, err := c.open(); err == nil {
			if c.current.calls == 0 {
				go c.current.conn.Close()
			}
			c.current = fresh
		}
	}
	c.current.calls++
	return c.current
}

// A replaced ClientConn is closed once its last call returns.
func (c *Conn) release(used *channel) {
	c.mu.Lock()
	defer c.mu.Unlock()
	used.calls--
	if used != c.current && used.calls == 0 {
		go used.conn.Close()
	}
}

func (c *Conn) Close() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.closed = true
	return c.current.conn.Close()
}

func (*channel) TagRPC(ctx context.Context, _ *stats.RPCTagInfo) context.Context   { return ctx }
func (*channel) HandleRPC(context.Context, stats.RPCStats)                         {}
func (*channel) TagConn(ctx context.Context, _ *stats.ConnTagInfo) context.Context { return ctx }

func (ch *channel) HandleConn(_ context.Context, event stats.ConnStats) {
	if _, ended := event.(*stats.ConnEnd); ended {
		ch.ended.Store(true)
	}
}
