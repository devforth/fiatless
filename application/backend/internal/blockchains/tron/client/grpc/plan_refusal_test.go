package grpc

import (
	"context"
	"net"
	"net/http"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/credits"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TronGrid answers a plan's refusal as plain HTTP/2 429, recorded keyless on mainnet 2026-12-08; grpc-go v1.85.0 hands
// it over as Unavailable with the body in its message, and the pacer reads the limit there.
func TestAPlansRefusalReachesThePacerThroughGRPCGo(t *testing.T) {
	var protocols http.Protocols
	protocols.SetUnencryptedHTTP2(true)
	server := &http.Server{Protocols: &protocols, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = w.Write([]byte("request credit rate exceeded the allowed_credit(300 credits/s), and the query server is " +
			"suspended for 5 s\n"))
	})}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = server.Serve(listener) }()
	defer server.Close()

	pacer := credits.NewPacer()
	var told []credits.Refusal
	pacer.OnRefusal(func(method string, refusal credits.Refusal) {
		if method != credits.BlockInfosMethod {
			t.Errorf("told of %s", method)
		}
		told = append(told, refusal)
	})
	client, err := NewTronClient(listener.Addr().String(), 0, false, "", "", pacer.UnaryClientInterceptor())
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	_, err = client.CanonicalTransactionInfoByBlockNum(context.Background(), 88671807)
	if status.Code(err) != codes.Unavailable {
		t.Fatalf("the refusal arrived as %v", err)
	}
	if len(told) != 1 || told[0].Limit != 300 || told[0].Suspended.Seconds() != 5 {
		t.Fatalf("the pacer was told %+v of %v", told, err)
	}
}
