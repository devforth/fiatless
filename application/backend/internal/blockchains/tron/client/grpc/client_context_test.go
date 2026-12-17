package grpc

import (
	"context"
	"errors"
	"testing"
	"time"

	"google.golang.org/grpc"

	"github.com/devforth/fiatless/application/backend/internal/blockchains/tron/address"
	api_tronpb "github.com/devforth/fiatless/application/backend/internal/proto/tron/api"
	core_tronpb "github.com/devforth/fiatless/application/backend/internal/proto/tron/core"
)

// Only the helper's RPC is implemented; the embedded nil interface panics on the rest.
type contextRecorder struct {
	api_tronpb.WalletClient
	seen []context.Context
}

func (r *contextRecorder) TriggerConstantContract(ctx context.Context, _ *core_tronpb.TriggerSmartContract, _ ...grpc.CallOption) (*api_tronpb.TransactionExtention, error) {
	r.seen = append(r.seen, ctx)
	return nil, ctx.Err()
}

func TestTheHelperDerivesItsTimeoutFromTheCallerContext(t *testing.T) {
	recorder := &contextRecorder{}
	client := &TronClient{client: recorder}
	owner := &address.TronAddress{}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := client.TriggerConstantContractContext(ctx, owner, owner, ""); !errors.Is(err, context.Canceled) {
		t.Fatalf("a cancelled caller returned %v, want context.Canceled", err)
	}
	if len(recorder.seen) != 1 {
		t.Fatalf("the RPC was reached %d times, want once", len(recorder.seen))
	}
	seen := recorder.seen[0]
	if !errors.Is(seen.Err(), context.Canceled) {
		t.Fatalf("the RPC ran with a context that outlives the caller: err=%v", seen.Err())
	}
	deadline, bounded := seen.Deadline()
	if !bounded || time.Until(deadline) > callTimeout {
		t.Fatalf("the RPC context is not bounded by callTimeout: deadline=%v bounded=%v", deadline, bounded)
	}
}
