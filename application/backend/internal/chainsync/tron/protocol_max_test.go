package tron

import (
	"context"
	"errors"
	"net"
	"os"
	"runtime"
	"runtime/metrics"
	"sync/atomic"
	"testing"
	"time"

	trongrpc "github.com/devforth/fiatless/application/backend/internal/blockchains/tron/client/grpc"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/grpcclient"
	"github.com/devforth/fiatless/application/backend/internal/httpclient"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"
)

// Pre-encoded answers, sent as they are: the node side builds no messages in this process.
type encodedReply []byte

type encodedCodec struct{}

func (encodedCodec) Marshal(v any) ([]byte, error) {
	if reply, ok := v.(encodedReply); ok {
		return reply, nil
	}
	return proto.Marshal(v.(proto.Message))
}

func (encodedCodec) Unmarshal(data []byte, v any) error {
	return proto.Unmarshal(data, v.(proto.Message))
}

func (encodedCodec) Name() string { return "proto" }

// One block of txs contract calls whose transaction infos carry logs of empty data, the cheapest log: its wire
// form is smallest against what it decodes into. Encoded with protowire, so the node holds bytes, not messages.
func logHeavyNode(t *testing.T, txs, logsPerTx int) (string, int) {
	t.Helper()
	var transactions []*api.TransactionExtention
	var list []byte
	log := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), rawAddress(9)[1:])
	for index := range txs {
		transactions = append(transactions, contractCall(t, byte(index+1), 1, 9, 0, true))
		info := protowire.AppendBytes(protowire.AppendTag(nil, 1, protowire.BytesType), rawHash(byte(index+1)))
		for range logsPerTx {
			info = protowire.AppendBytes(protowire.AppendTag(info, 8, protowire.BytesType), log)
		}
		list = protowire.AppendBytes(protowire.AppendTag(list, 1, protowire.BytesType), info)
	}
	block, err := proto.Marshal(testBlock(8, 8, 7, transactions...))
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
	return listener.Addr().String(), len(list)
}

func livePeak(read func()) uint64 {
	live := []metrics.Sample{{Name: "/gc/heap/live:bytes"}}
	runtime.GC()
	metrics.Read(live)
	base := live[0].Value.Uint64()
	var peak atomic.Uint64
	stop, sampled := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(sampled)
		for {
			select {
			case <-stop:
				return
			case <-time.After(5 * time.Millisecond):
				metrics.Read(live)
				peak.Store(max(peak.Load(), live[0].Value.Uint64()))
			}
		}
	}()
	read()
	close(stop)
	<-sampled
	return max(peak.Load(), base) - base
}

// The largest transaction info the client takes, of the cheapest logs: what one block's read holds at its peak,
// against the run. A prefetched read is given its byte share and refuses it before receiving it, so depth such
// blocks never sit in memory together. FIATLESS_TRON_PROTOCOL_MAX=1 serves it at the 256 MiB ceiling; by default
// a sixteenth.
func TestATransactionInfoAtTheCeilingIsReadOnceAndNeverPrefetched(t *testing.T) {
	const txs = 16
	logsPerTx := grpcclient.MaxResponseBytes / 25 / txs * 15 / 16 / 16
	if os.Getenv("FIATLESS_TRON_PROTOCOL_MAX") == "1" {
		logsPerTx *= 16
	}
	address, answered := logHeavyNode(t, txs, logsPerTx)
	client, err := trongrpc.NewTronClient(address, 0, false, "", "")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = client.Close() })
	source, err := NewRPCSource(NewNodeRPC(client), RPCSourceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	streamed := scan.Envelopes(source)

	var logs int
	started := time.Now()
	grew := livePeak(func() {
		_, err = streamed.Block(context.Background(), 8, func(observation Observation) error {
			logs += len(observation.Logs)
			return nil
		})
	})
	took := time.Since(started)
	if err != nil || logs != txs*logsPerTx {
		t.Fatalf("read %d of %d logs: %v", logs, txs*logsPerTx, err)
	}
	t.Logf("%d logs in a %d MiB transaction info: read in %s against the 60 s run, live heap +%d MiB (%.1fx the answer)",
		logs, answered>>20, took.Round(time.Millisecond), grew>>20, float64(grew)/float64(answered))

	share := httpclient.WithReadBudget(context.Background(), 64<<20/8)
	started = time.Now()
	grew = livePeak(func() {
		_, err = streamed.Block(share, 8, func(Observation) error { return nil })
	})
	if !errors.Is(err, httpclient.ErrOverReadBudget) || grew > 16<<20 {
		t.Fatalf("a prefetched read of it = %v, live heap +%d MiB; want it refused before it is received", err, grew>>20)
	}
	t.Logf("a prefetched read refused it in %s, live heap +%d MiB", time.Since(started).Round(time.Millisecond), grew>>20)
}
