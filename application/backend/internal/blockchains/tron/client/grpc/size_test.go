package grpc

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/grpcclient"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	api_tronpb "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core_tronpb "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

// A provider's quota refusal shares the code.
var errResourceExhausted = status.Error(codes.ResourceExhausted, "daily request quota exceeded")

// One contract call that logged megabytes: a block's transaction info has no cap near grpc-go's default 4 MiB.
type loggingNode struct {
	api_tronpb.UnimplementedWalletServer
	logBytes int
}

func (n loggingNode) GetTransactionInfoByBlockNum(
	context.Context, *api_tronpb.NumberMessage,
) (*api_tronpb.TransactionInfoList, error) {
	return &api_tronpb.TransactionInfoList{TransactionInfo: []*core_tronpb.TransactionInfo{{
		Id:  bytes.Repeat([]byte{7}, 32),
		Log: []*core_tronpb.TransactionInfo_Log{{Data: bytes.Repeat([]byte{1}, n.logBytes)}},
	}}}, nil
}

func serveLoggingNode(t *testing.T, logBytes int) string {
	t.Helper()
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.MaxSendMsgSize(1 << 30))
	api_tronpb.RegisterWalletServer(server, loggingNode{logBytes: logBytes})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)
	return listener.Addr().String()
}

// grpc-go's default 4 MiB froze the scanner on such a block: every read of it failed, every cycle.
func TestABlockWhoseTransactionInfoPassesFourMiBIsRead(t *testing.T) {
	address := serveLoggingNode(t, 6<<20)
	client, err := NewTronClient(address, 0, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })

	infos, err := client.CanonicalTransactionInfoByBlockNum(context.Background(), 100)
	if err != nil {
		t.Fatalf("a 6 MiB transaction info was refused: %v", err)
	}
	if len(infos) != 1 || len(infos[0].GetLog()[0].GetData()) != 6<<20 {
		t.Fatalf("read %d infos, want the one with its 6 MiB log", len(infos))
	}
}

// A read with a byte budget takes an answer of exactly what it has left and refuses a longer one before
// receiving it, as its own refusal, never the node-too-large one: the answer may be valid.
func TestABudgetedReadTakesWhatItHasLeftAndNoMore(t *testing.T) {
	address := serveLoggingNode(t, 1<<20)
	client, err := NewTronClient(address, 0, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	infos, err := client.CanonicalTransactionInfoByBlockNum(context.Background(), 100)
	if err != nil {
		t.Fatal(err)
	}
	size := int64(proto.Size(&api_tronpb.TransactionInfoList{TransactionInfo: infos}))

	exact := httpclient.WithReadBudget(context.Background(), size)
	if _, err := client.CanonicalTransactionInfoByBlockNum(exact, 100); err != nil {
		t.Fatalf("an answer of exactly the %d bytes left was refused: %v", size, err)
	}
	if left := httpclient.ReadBudgetOf(exact).Remaining(); left != 0 {
		t.Fatalf("the read has %d bytes left after taking all of them", left)
	}
	_, err = client.CanonicalTransactionInfoByBlockNum(httpclient.WithReadBudget(context.Background(), size-1), 100)
	// "passed the": grpc refused it from its length, so it was never received.
	if !errors.Is(err, httpclient.ErrOverReadBudget) || grpcclient.ResponseTooLarge(err) ||
		!strings.Contains(err.Error(), "passed the") {
		t.Fatalf("an answer one byte past what was left = %v, want it refused before it was received", err)
	}
}

// Past the limit the refusal is told apart from every other ResourceExhausted, through any wrapping.
func TestAnAnswerPastTheReceiveLimitIsToldApart(t *testing.T) {
	address := serveLoggingNode(t, 2<<20)
	conn, err := grpcclient.NewClient(address, grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(1<<20)))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = conn.Close() })
	client := &TronClient{client: api_tronpb.NewWalletClient(conn), conn: conn}

	_, err = client.CanonicalTransactionInfoByBlockNum(context.Background(), 100)
	if err == nil || !grpcclient.ResponseTooLarge(err) || !grpcclient.ResponseTooLarge(fmt.Errorf("read: %w", err)) {
		t.Fatalf("an answer past the limit = %v, want it told apart as too large", err)
	}
	if grpcclient.ResponseTooLarge(fmt.Errorf("Tron GetNowBlock2: %w", errResourceExhausted)) {
		t.Fatal("a quota refusal was read as an answer too large")
	}
}
