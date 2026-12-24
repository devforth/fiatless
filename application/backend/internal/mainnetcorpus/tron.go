package mainnetcorpus

import (
	"encoding/hex"
	"net"
	"testing"

	trongrpc "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/grpc"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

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
	node, err := trongrpc.NewTronClient(serveTron(t), 1000, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = node.Close() })
	return node
}

// The recorded WalletSolidity node's address, to dial as the product does (treasuryreaders.DialTronSolidity).
func TronSolidityAddress(t testing.TB) string {
	t.Helper()
	return serveTron(t)
}

func serveTron(t testing.TB) string {
	t.Helper()
	answers, err := openCorpus("tron.json.gz", grpcExchange.key)
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	proxy := &tronServer{t: t, answers: answers}
	server := grpc.NewServer(grpc.ForceServerCodec(rawCodec{}), grpc.UnknownServiceHandler(proxy.handle))
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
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
	t       testing.TB
	answers map[string]grpcExchange
}

func (s *tronServer) handle(_ any, stream grpc.ServerStream) error {
	method, _ := grpc.MethodFromServerStream(stream)
	var request frame
	if err := stream.RecvMsg(&request); err != nil {
		return err
	}
	key := grpcExchange{Method: method, Request: hex.EncodeToString(request.data)}.key()
	exchange, ok := s.answers[key]
	if !ok {
		s.t.Errorf("the mainnet corpus has no answer for %s (see package mainnetcorpus)", key)
		return status.Error(codes.Unimplemented, "no recorded answer")
	}
	if exchange.Code != uint32(codes.OK) {
		return status.Error(codes.Code(exchange.Code), exchange.Message)
	}
	return stream.SendMsg(&frame{data: exchange.Response})
}
