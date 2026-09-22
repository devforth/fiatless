package grpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc"

	"fiatless/pkg/blockchains/tron/address"
	api_tronpb "fiatless/pkg/proto/tron/api"
	core_tronpb "fiatless/pkg/proto/tron/core"
)

// Only the helpers' four RPCs are implemented; the embedded nil interface panics on the rest.
type contextRecorder struct {
	api_tronpb.WalletClient
	seen []context.Context
}

func (r *contextRecorder) record(ctx context.Context) error {
	r.seen = append(r.seen, ctx)
	return ctx.Err()
}

func (r *contextRecorder) CreateTransaction2(ctx context.Context, _ *core_tronpb.TransferContract, _ ...grpc.CallOption) (*api_tronpb.TransactionExtention, error) {
	return nil, r.record(ctx)
}

func (r *contextRecorder) TriggerContract(ctx context.Context, _ *core_tronpb.TriggerSmartContract, _ ...grpc.CallOption) (*api_tronpb.TransactionExtention, error) {
	return nil, r.record(ctx)
}

func (r *contextRecorder) GetNowBlock2(ctx context.Context, _ *api_tronpb.EmptyMessage, _ ...grpc.CallOption) (*api_tronpb.BlockExtention, error) {
	return nil, r.record(ctx)
}

func (r *contextRecorder) GetBlockByNum2(ctx context.Context, _ *api_tronpb.NumberMessage, _ ...grpc.CallOption) (*api_tronpb.BlockExtention, error) {
	return nil, r.record(ctx)
}

func TestHelpersDeriveTheirTimeoutFromTheCallerContext(t *testing.T) {
	recorder := &contextRecorder{}
	client := &TronClient{client: recorder}
	owner := &address.TronAddress{}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	calls := []struct {
		name string
		call func() error
	}{
		{"TransferContext", func() error { _, err := client.TransferContext(ctx, owner, owner, 1); return err }},
		{"TriggerContractContext", func() error {
			_, err := client.TriggerContractContext(ctx, owner, owner, "", 0, 0, 0)
			return err
		}},
		{"GetNowBlockContext", func() error { _, err := client.GetNowBlockContext(ctx); return err }},
		{"GetBlockByNumContext", func() error { _, err := client.GetBlockByNumContext(ctx, 1); return err }},
	}
	for index, tc := range calls {
		if err := tc.call(); !errors.Is(err, context.Canceled) {
			t.Fatalf("%s with a cancelled caller returned %v, want context.Canceled", tc.name, err)
		}
		if len(recorder.seen) != index+1 {
			t.Fatalf("%s did not reach the RPC exactly once: %d calls", tc.name, len(recorder.seen))
		}
		seen := recorder.seen[index]
		if !errors.Is(seen.Err(), context.Canceled) {
			t.Fatalf("%s invoked the RPC with a context that outlives the caller: err=%v", tc.name, seen.Err())
		}
		deadline, bounded := seen.Deadline()
		if !bounded || time.Until(deadline) > callTimeout {
			t.Fatalf("%s RPC context is not bounded by callTimeout: deadline=%v bounded=%v", tc.name, deadline, bounded)
		}
	}
}
