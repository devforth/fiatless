package mainnetcorpus

import (
	"context"
	"encoding/hex"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
	"time"

	trongrpc "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/grpc"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
)

// TronGrid's public gRPC: the transport the product speaks, and the same service as https://api.trongrid.io.
var tronEndpoints = map[string]string{
	"wallet":   "grpc.trongrid.io:50051",
	"solidity": "grpc.trongrid.io:50052",
}

// TronGrid allows three keyless requests a second, then refuses every request for five seconds.
const tronRecordPause = 800 * time.Millisecond

func tronRetry(call func() error) error {
	for attempt := 1; ; attempt++ {
		err := call()
		if attempt == 6 || err == nil || !strings.Contains(err.Error(), "request rate exceeded") {
			return err
		}
		time.Sleep(6 * time.Second)
	}
}

// One gRPC call and TronGrid's answer: the response's wire bytes, or the status it refused with.
type grpcExchange struct {
	Method   string `json:"method"`
	Request  string `json:"request"`
	Code     uint32 `json:"code"`
	Message  string `json:"message,omitempty"`
	Response []byte `json:"response,omitempty"`
}

func (e grpcExchange) key() string { return e.Method + " " + e.Request }

// The product's Tron client, on the recorded full node.
func Tron(t testing.TB) *trongrpc.TronClient {
	t.Helper()
	node, err := trongrpc.NewTronClient(serveTron(t, "wallet"), 1000, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = node.Close() })
	return node
}

// The recorded WalletSolidity node's address, to dial as the product does (treasuryreaders.DialTronSolidity).
func TronSolidityAddress(t testing.TB) string {
	t.Helper()
	return serveTron(t, "solidity")
}

func serveTron(t testing.TB, node string) string {
	t.Helper()
	answers, err := openCorpus("tron.json.gz", grpcExchange.key)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &tronServer{t: t, corpus: answers, endpoint: tronEndpoints[node]}
	server := grpc.NewServer(grpc.ForceServerCodec(rawCodec{}), grpc.UnknownServiceHandler(proxy.handle))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(func() {
		server.Stop()
		proxy.close()
	})
	return listener.Addr().String()
}

// Carries a message's wire bytes untouched, both ways.
type frame struct{ data []byte }

type rawCodec struct{}

func (rawCodec) Marshal(v any) ([]byte, error) { return v.(*frame).data, nil }

func (rawCodec) Unmarshal(data []byte, v any) error {
	v.(*frame).data = append([]byte(nil), data...)
	return nil
}

func (rawCodec) Name() string { return "proto" }

type tronServer struct {
	t        testing.TB
	corpus   *corpus[grpcExchange]
	endpoint string

	mu       sync.Mutex
	upstream *grpc.ClientConn
}

func (s *tronServer) handle(_ any, stream grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(stream)
	var request frame
	if err := stream.RecvMsg(&request); err != nil {
		return err
	}
	key := grpcExchange{Method: method, Request: hex.EncodeToString(request.data)}.key()
	exchange, ok := s.corpus.lookup(key)
	if !ok && recordLive {
		var err error
		if exchange, err = s.record(stream.Context(), method, request.data); err != nil {
			s.t.Errorf("record %s: %v", method, err)
			return status.Error(codes.Unavailable, err.Error())
		}
		ok = true
	}
	if !ok {
		s.t.Errorf("the mainnet corpus has no answer for %s; re-record it (see package mainnetcorpus)", key)
		return status.Error(codes.Unimplemented, "no recorded answer")
	}
	if exchange.Code != uint32(codes.OK) {
		return status.Error(codes.Code(exchange.Code), exchange.Message)
	}
	return stream.SendMsg(&frame{data: exchange.Response})
}

// A refusal with a status is the node's answer and is kept; a transport failure is not an answer.
func (s *tronServer) record(ctx context.Context, method string, request []byte) (grpcExchange, error) {
	conn, err := s.dial()
	if err != nil {
		return grpcExchange{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Minute)
	defer cancel()
	var response frame
	err = tronRetry(func() error {
		time.Sleep(tronRecordPause)
		response = frame{}
		return conn.Invoke(ctx, method, &frame{data: request}, &response, grpc.ForceCodec(rawCodec{}))
	})
	exchange := grpcExchange{Method: method, Request: hex.EncodeToString(request), Response: response.data}
	if err != nil {
		answer, ok := status.FromError(err)
		if !ok || answer.Code() == codes.Unavailable || answer.Code() == codes.DeadlineExceeded ||
			answer.Code() == codes.Canceled || answer.Code() == codes.ResourceExhausted {
			return grpcExchange{}, fmt.Errorf("TronGrid gave no answer: %w", err)
		}
		exchange.Code, exchange.Message, exchange.Response = uint32(answer.Code()), answer.Message(), nil
	}
	s.corpus.store(exchange)
	return exchange, nil
}

func (s *tronServer) dial() (*grpc.ClientConn, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.upstream == nil {
		conn, err := grpc.NewClient(s.endpoint, grpc.WithTransportCredentials(insecure.NewCredentials()))
		if err != nil {
			return nil, err
		}
		s.upstream = conn
	}
	return s.upstream, nil
}

func (s *tronServer) close() {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.upstream != nil {
		_ = s.upstream.Close()
	}
}
