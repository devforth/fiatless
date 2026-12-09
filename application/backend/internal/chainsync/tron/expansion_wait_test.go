package tron

import (
	"context"
	"errors"
	"net"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	trongrpc "github.com/devforth/fiatless/application/backend/pkg/blockchains/tron/client/grpc"
	"github.com/devforth/fiatless/application/backend/pkg/httpclient"
	api "github.com/devforth/fiatless/application/backend/pkg/proto/tron/api"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// A node's transaction info of empty logs, 2 bytes each on the wire, decoded to some 60 times its size: 8 MiB took
// 481 MiB, and 256 MiB of them would take 15 GiB (round 29, R29N-TRON-EXPANSION). It is refused before it decodes,
// as the named wait the runbook gives a door for.
func TestATransactionInfoOfEmptyLogsIsANamedWaitAndNeverDecodes(t *testing.T) {
	info := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), rawHash(1))
	for range 4 << 20 {
		info = protowire.AppendBytes(protowire.AppendTag(info, 8, protowire.BytesType), nil)
	}
	list := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), info)
	block, err := proto.Marshal(testBlock(8, 8, 7, contractCall(t, 1, 1, 9, 0, true)))
	if err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	server := grpc.NewServer(grpc.MaxSendMsgSize(1<<30), grpc.ForceServerCodec(encodedCodec{}))
	answer := func(reply []byte) grpc.MethodHandler {
		return func(_ any, _ context.Context, decode func(any) error, _ grpc.UnaryServerInterceptor) (any, error) {
			if err := decode(&api.NumberMessage{}); err != nil {
				return nil, err
			}
			return encodedReply(reply), nil
		}
	}
	server.RegisterService(&grpc.ServiceDesc{ServiceName: "protocol.Wallet", HandlerType: (*any)(nil),
		Methods: []grpc.MethodDesc{
			{MethodName: "GetBlockByNum2", Handler: answer(block)},
			{MethodName: "GetTransactionInfoByBlockNum", Handler: answer(list)},
		}}, struct{}{})
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	client, err := trongrpc.NewTronClient(listener.Addr().String(), 0, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	source, err := NewRPCSource(NewNodeRPC(client), RPCSourceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	grew := livePeak(func() { _, err = source.Block(context.Background(), 8) })
	var named *scan.ReadFailure
	if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge ||
		!strings.Contains(err.Error(), "more entries than its size holds") {
		t.Fatalf("a transaction info of empty logs = %v, want the named wait", err)
	}
	if grew > 64<<20 {
		t.Fatalf("%d MiB of empty logs held %d MiB of live heap", len(list)>>20, grew>>20)
	}
	// Read ahead under a byte share it is refused the same way, never as over its share, which the scanner
	// would read again unbudgeted as possibly valid.
	_, err = source.Block(httpclient.WithReadBudget(context.Background(), int64(len(list))*2), 8)
	if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge || errors.Is(err, httpclient.ErrOverReadBudget) {
		t.Fatalf("a read ahead of it = %v, want the named wait", err)
	}
	t.Logf("%d MiB of empty logs refused, live heap +%d MiB", len(list)>>20, grew>>20)
}
