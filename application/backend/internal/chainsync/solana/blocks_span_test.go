package solana

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"

	solanaclient "github.com/devforth/fiatless/application/backend/internal/blockchains/solana/client"

	solanarpc "github.com/gagliardetto/solana-go/rpc"
	"github.com/gagliardetto/solana-go/rpc/jsonrpc"
)

// A plan that answers getBlocks only over a few slots, as QuickNode's free plan did (2026-09-17).
type spanCappedRPC struct {
	*fakeRPC
	widest  uint64
	refusal error
	asked   [][2]uint64
	at      []solanarpc.CommitmentType
}

func (r *spanCappedRPC) GetBlocks(
	ctx context.Context, start uint64, end *uint64, commitment solanarpc.CommitmentType,
) (solanarpc.BlocksResult, error) {
	r.asked = append(r.asked, [2]uint64{start, *end})
	r.at = append(r.at, commitment)
	if *end-start > r.widest {
		return nil, r.refusal
	}
	return r.fakeRPC.GetBlocks(ctx, start, end, commitment)
}

func cappedNode(widest uint64, refusal error) *spanCappedRPC {
	blocks := map[uint64]*solanarpc.GetBlockResult{}
	for slot := uint64(900); slot <= 1000; slot++ {
		blocks[slot] = testBlock(byte(slot), byte(slot-1))
	}
	return &spanCappedRPC{fakeRPC: &fakeRPC{slot: 1000, blocks: blocks}, widest: widest, refusal: refusal}
}

func TestAPlanThatCapsTheBlocksSpanIsRefusedInOnePlainLine(t *testing.T) {
	quickNode := &jsonrpc.RPCError{Code: -32615, Message: "getBlocks is limited to a 5 range"}
	rpc := cappedNode(5, fmt.Errorf("rpc call getBlocks(): %w", quickNode))
	err := VerifyBlocksSpan(context.Background(), rpc)
	if !errors.Is(err, ErrBlocksSpanRefused) {
		t.Fatalf("a plan capped at 5 slots: %v, want ErrBlocksSpanRefused", err)
	}
	want := "the Solana node at SOLANA_NODE_URL refuses getBlocks over 64 slots, which the scanner needs to prove a " +
		"skipped slot empty: pick a node plan that allows that span or run your own node"
	if err.Error() != want {
		t.Fatalf("refusal = %q, want %q", err.Error(), want)
	}
	for _, raw := range []string{"-32615", "limited to"} {
		if strings.Contains(err.Error(), raw) {
			t.Fatalf("refusal %q quotes the node's own words (%s)", err.Error(), raw)
		}
	}
	// The span the scanner asks, ending at the finalized head.
	if len(rpc.asked) != 1 || rpc.asked[0] != [2]uint64{936, 1000} || rpc.at[0] != solanarpc.CommitmentFinalized {
		t.Fatalf("asked %v at %v, want slots 936..1000 at finalized", rpc.asked, rpc.at)
	}
}

func TestOnlyARefusalTheNodeAnsweredDecidesTheBlocksSpan(t *testing.T) {
	for name, rpc := range map[string]RPC{
		"a node that serves the span": cappedNode(64, nil),
		"a 429": cappedNode(5, &jsonrpc.RPCError{Code: http.StatusTooManyRequests,
			Message: "Too many requests for a specific RPC call"}),
		"inside the node's Retry-After": cappedNode(5, fmt.Errorf("rpc call getBlocks(): %w",
			solanaclient.ErrNodeAskedToWait)),
		"a dropped connection": cappedNode(5, errors.New("read tcp: connection reset by peer")),
		"a node with no head":  &fakeRPC{},
	} {
		t.Run(name, func(t *testing.T) {
			if err := VerifyBlocksSpan(context.Background(), rpc); err != nil {
				t.Fatalf("%s left Solana out: %v", name, err)
			}
		})
	}
}
