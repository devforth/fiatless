package tron

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	api "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// The client's own refusal, as grpc-go words it (pinned by a real round trip in the client's tests).
var receiveLimitRefusal = status.Error(codes.ResourceExhausted, "grpc: received message larger than max (300 vs. 200)")

type oversizedRPC struct {
	*fakeTronRPC
	blockErr, infoErr error
}

func (r oversizedRPC) GetBlockByNum(ctx context.Context, number int64) (*api.BlockExtention, error) {
	if r.blockErr != nil {
		return nil, fmt.Errorf("Tron GetBlockByNum2(%d): %w", number, r.blockErr)
	}
	return r.fakeTronRPC.GetBlockByNum(ctx, number)
}

func (r oversizedRPC) GetTransactionInfoByBlockNum(ctx context.Context, number int64) ([]*core.TransactionInfo, error) {
	if r.infoErr != nil {
		return nil, fmt.Errorf("Tron GetTransactionInfoByBlockNum(%d): %w", number, r.infoErr)
	}
	return r.fakeTronRPC.GetTransactionInfoByBlockNum(ctx, number)
}

// It retried the same block forever as read_block_failed; it waits by name, as Solana's and XRPL's do.
func TestABlockPastTheReceiveLimitIsANamedWait(t *testing.T) {
	block := &fakeTronRPC{blocks: map[int64]*api.BlockExtention{8: testBlock(8, 8, 7)},
		infos: map[int64][]*core.TransactionInfo{8: {}}}
	for name, rpc := range map[string]oversizedRPC{
		"block":            {fakeTronRPC: block, blockErr: receiveLimitRefusal},
		"transaction info": {fakeTronRPC: block, infoErr: receiveLimitRefusal},
	} {
		source, err := NewRPCSource(rpc, RPCSourceConfig{})
		if err != nil {
			t.Fatal(err)
		}
		_, err = source.Block(context.Background(), 8)
		var named *scan.ReadFailure
		if !errors.As(err, &named) || named.Reason != NodeResponseTooLarge ||
			!strings.Contains(err.Error(), "TRON_NODE_ADDRESS") || !strings.Contains(err.Error(), "larger than max") {
			t.Fatalf("%s past the receive limit = %v, want the named wait and its next step", name, err)
		}
	}

	quota := oversizedRPC{fakeTronRPC: block, infoErr: status.Error(codes.ResourceExhausted, "quota exceeded")}
	source, err := NewRPCSource(quota, RPCSourceConfig{})
	if err != nil {
		t.Fatal(err)
	}
	var named *scan.ReadFailure
	if _, err := source.Block(context.Background(), 8); err == nil || errors.As(err, &named) {
		t.Fatalf("a provider's quota refusal = %v, want a plain read failure, not the size wait", err)
	}
}
