package grpcclient

import (
	"strings"

	"github.com/devforth/fiatless/application/backend/internal/httpclient"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// grpc-go's default is 4 MiB, which a Tron block's transaction info passes once one contract logs megabytes.
const MaxResponseBytes = 256 << 20

var maxResponse = grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(MaxResponseBytes), grpc.ForceCodecV2(boundedCodec{}))

// grpc-go's default reads a header list up to 16 MiB.
var maxHeaders = grpc.WithMaxHeaderListSize(httpclient.MaxResponseHeaderBytes)

// ResponseTooLarge is grpc-go's refusal of an answer past the receive limit, which has no code of its own, or the
// codec's of one listing more entries than its size holds.
func ResponseTooLarge(err error) bool {
	return pastReceiveLimit(err) ||
		(status.Code(err) == codes.Internal && strings.Contains(status.Convert(err).Message(), errAnswerExpands.Error()))
}

func pastReceiveLimit(err error) bool {
	return status.Code(err) == codes.ResourceExhausted && strings.Contains(status.Convert(err).Message(), "larger than max")
}
