package grpcclient

import (
	"strings"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// grpc-go's default is 4 MiB, which a Tron block's transaction info passes once one contract logs megabytes.
const MaxResponseBytes = 256 << 20

var maxResponse = grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(MaxResponseBytes))

// ResponseTooLarge is grpc-go's refusal of an answer past the receive limit; it has no code of its own.
func ResponseTooLarge(err error) bool {
	return status.Code(err) == codes.ResourceExhausted && strings.Contains(status.Convert(err).Message(), "larger than max")
}
