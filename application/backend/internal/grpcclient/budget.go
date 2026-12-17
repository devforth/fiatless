package grpcclient

import (
	"context"
	"fmt"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
)

// A budgeted call may receive only what its read has left: grpc refuses a longer message before reading it.
func budgeted(
	ctx context.Context, reply any, opts []grpc.CallOption, invoke func([]grpc.CallOption) error,
) error {
	budget := httpclient.ReadBudgetOf(ctx)
	if budget == nil {
		return invoke(opts)
	}
	left := budget.Remaining()
	if left > MaxResponseBytes {
		return invoke(opts)
	}
	err := invoke(append(opts, grpc.MaxCallRecvMsgSize(int(left))))
	if pastReceiveLimit(err) {
		// Not the client's ceiling: the answer may be valid, and the caller reads it without a budget.
		return fmt.Errorf("%w: the answer passed the %d bytes left", httpclient.ErrOverReadBudget, left)
	}
	if message, ok := reply.(proto.Message); ok && err == nil {
		return budget.Take(int64(proto.Size(message)))
	}
	return err
}
