package solana

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"testing"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan/scantest"
	solanaclient "github.com/devforth/fiatless/application/backend/pkg/blockchains/solana/client"

	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

type listCountingRPC struct {
	*fakeRPC
	listed int
}

func (r *listCountingRPC) GetBlocks(
	ctx context.Context, start uint64, end *uint64, commitment solanarpc.CommitmentType,
) (solanarpc.BlocksResult, error) {
	r.listed++
	return r.fakeRPC.GetBlocks(ctx, start, end, commitment)
}

// D2 (nile2, 2026-11-17): a refused read says nothing of its slot, so the source asks nothing more to prove the slot
// skipped: under a cap that spends what refused it, and a prefetch's refusal is a miss its step reads again.
func TestARefusedReadAsksTheNodeNothingMore(t *testing.T) {
	for name, refusal := range map[string]error{
		"a 429": &jsonrpc.RPCError{Code: http.StatusTooManyRequests,
			Message: "Too many requests for a specific RPC call"},
		"inside the node's Retry-After": fmt.Errorf("rpc call getBlock(): %w", solanaclient.ErrNodeAskedToWait),
	} {
		t.Run(name, func(t *testing.T) {
			rpc := &listCountingRPC{fakeRPC: &fakeRPC{
				slot: 102,
				blocks: map[uint64]*solanarpc.GetBlockResult{
					100: testBlock(0x10, 0x0f), 101: testBlock(0x11, 0x10), 102: testBlock(0x12, 0x11),
				},
				fetchErr: map[uint64]error{101: refusal},
			}}
			_, err := scantest.Collect[Observation](context.Background(), testSource(t, rpc), 101)
			if !solanaclient.Refused(err) || errors.Is(err, ErrSlotSkipped) || rpc.listed != 0 {
				t.Fatalf("a refused read: %v after %d getBlocks; want the refusal and none", err, rpc.listed)
			}
		})
	}
}
