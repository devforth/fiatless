package testutil

import (
	"context"
	"encoding/pem"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// What a connection that stops answering may cost a client: a ping after 15 s of silence, 10 s for its answer, slack.
const DeadConnectionBound = 30 * time.Second

// A TCP proxy that can go silent on the connections it holds, as a dead route does, while new connections pass.
type Blackhole struct {
	Addr     string
	accepted atomic.Int64
	mu       sync.Mutex
	pipes    []*blackholePipe
}

type blackholePipe struct {
	client, server net.Conn
	frozen         atomic.Bool
}

func NewBlackhole(tb testing.TB, target string) *Blackhole {
	tb.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		tb.Fatalf("listen for the proxy: %v", err)
	}
	b := &Blackhole{Addr: listener.Addr().String()}
	go func() {
		for {
			client, err := listener.Accept()
			if err != nil {
				return
			}
			b.accepted.Add(1)
			server, err := net.Dial("tcp", target)
			if err != nil {
				_ = client.Close()
				continue
			}
			pipe := &blackholePipe{client: client, server: server}
			b.mu.Lock()
			b.pipes = append(b.pipes, pipe)
			b.mu.Unlock()
			go pipe.forward(server, client)
			go pipe.forward(client, server)
		}
	}()
	tb.Cleanup(func() {
		_ = listener.Close()
		b.mu.Lock()
		defer b.mu.Unlock()
		for _, pipe := range b.pipes {
			_ = pipe.client.Close()
			_ = pipe.server.Close()
		}
	})
	return b
}

// Once frozen, bytes are dropped and a close is not passed on.
func (p *blackholePipe) forward(to, from net.Conn) {
	buffer := make([]byte, 32<<10)
	for {
		n, err := from.Read(buffer)
		if n > 0 && !p.frozen.Load() {
			if _, err := to.Write(buffer[:n]); err != nil {
				return
			}
		}
		if err != nil {
			if !p.frozen.Load() {
				_ = to.Close()
			}
			return
		}
	}
}

// Stops forwarding both ways on every connection open now; both sockets stay open.
func (b *Blackhole) Freeze() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, pipe := range b.pipes {
		pipe.frozen.Store(true)
	}
}

// The connections clients have opened through the proxy.
func (b *Blackhole) Dials() int64 { return b.accepted.Load() }

// Freezes the proxy after call succeeds, then calls until one succeeds within the bound over exactly one new connection.
func (b *Blackhole) RequireRecovery(tb testing.TB, perCall time.Duration, call func(context.Context) error) {
	tb.Helper()
	attempt := func() error {
		ctx, cancel := context.WithTimeout(context.Background(), perCall)
		defer cancel()
		return call(ctx)
	}
	if err := attempt(); err != nil {
		tb.Fatalf("the call before the connection went silent: %v", err)
	}
	before := b.Dials()
	b.Freeze()
	frozen := time.Now()
	for {
		err := attempt()
		elapsed := time.Since(frozen)
		if err == nil {
			if elapsed > DeadConnectionBound || b.Dials()-before != 1 {
				tb.Fatalf("a call succeeded %s after the connection went silent, over %d new connections; want "+
					"within %s over 1", elapsed.Round(time.Second), b.Dials()-before, DeadConnectionBound)
			}
			tb.Logf("recovered %s after the connection went silent", elapsed.Round(time.Millisecond))
			return
		}
		if elapsed > DeadConnectionBound {
			tb.Fatalf("every call for %s after the connection went silent failed, over %d new connections; "+
				"the last: %v", elapsed.Round(time.Second), b.Dials()-before, err)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// Makes the system roots trust httptest's certificate; call from TestMain before any TLS (Go reads SSL_CERT_FILE on Linux).
func TrustTestTLS() (func(), error) {
	server := httptest.NewTLSServer(http.NotFoundHandler())
	certificate := server.Certificate()
	server.Close()
	file, err := os.CreateTemp("", "httptest-root-*.pem")
	if err != nil {
		return nil, err
	}
	remove := func() { _ = os.Remove(file.Name()) }
	err = pem.Encode(file, &pem.Block{Type: "CERTIFICATE", Bytes: certificate.Raw})
	if closeErr := file.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Setenv("SSL_CERT_FILE", file.Name())
	}
	if err != nil {
		remove()
		return nil, err
	}
	return remove, nil
}
