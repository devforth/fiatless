package solana

import (
	"context"
	"errors"
	"fmt"

	solanaclient "github.com/devforth/fiatless/application/backend/internal/blockchains/solana/client"

	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

// A plan that caps getBlocks below the span a skipped slot is proven empty with: the scanner would wait on the first one.
var ErrBlocksSpanRefused = fmt.Errorf("the Solana node at SOLANA_NODE_URL refuses getBlocks over %d slots, which the "+
	"scanner needs to prove a skipped slot empty: pick a node plan that allows that span or run your own node",
	skipConfirmLookahead)

// Asked once at start, below the finalized head. Only a refusal the node answered decides: a 429, a timeout or a
// dropped connection says nothing of the plan, and the scanner meets those anyway.
func VerifyBlocksSpan(ctx context.Context, rpc RPC) error {
	head, err := rpc.GetLatestBlockhash(ctx, solanarpc.CommitmentFinalized)
	if err != nil || head == nil || head.Context.Slot < skipConfirmLookahead {
		return nil
	}
	end := head.Context.Slot
	_, err = rpc.GetBlocks(ctx, end-skipConfirmLookahead, &end, solanarpc.CommitmentFinalized)
	var refusal *jsonrpc.RPCError
	if errors.As(err, &refusal) && !solanaclient.Refused(err) {
		return ErrBlocksSpanRefused
	}
	return nil
}
