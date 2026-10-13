package chains

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"fiatless/internal/chainsync/scan"
	tronruntime "fiatless/internal/chainsync/tron/runtime"
	"fiatless/internal/testutil"

	"google.golang.org/grpc"
)

// A restart reads the genesis block, then, last, the block the scanner stopped at: a node silent there composes.
func TestATronRestartComposesOnANodeSilentAtItsLastRead(t *testing.T) {
	bound := scan.ProvisionReadTimeout
	t.Cleanup(func() { scan.ProvisionReadTimeout = bound })
	scan.ProvisionReadTimeout = time.Second
	db := testutil.NewPostgresDB(t)
	seedBuiltinBindingNetworks(t, db)
	first, err := provisionTronChain(t, db, startTronCompositionNode(t, tronruntime.NileReference), nil)
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	_ = first.Close()

	var asked atomic.Int64
	silentAfterGenesis := grpc.UnaryInterceptor(func(
		ctx context.Context, request any, _ *grpc.UnaryServerInfo, handler grpc.UnaryHandler,
	) (any, error) {
		if asked.Add(1) > 1 {
			<-ctx.Done()
			return nil, ctx.Err()
		}
		return handler(ctx, request)
	})
	started := time.Now()
	restarted, err := provisionTronChain(t, db,
		startTronCompositionNode(t, tronruntime.NileReference, silentAfterGenesis), nil)
	if err != nil {
		t.Fatalf("a restart on a node silent after its genesis read: %v, want Tron composed", err)
	}
	t.Cleanup(func() { _ = restarted.Close() })
	if took := time.Since(started); asked.Load() != 2 || took < scan.ProvisionReadTimeout {
		t.Fatalf("asked %d times in %s, want the genesis read and one bounded read of the stored block", asked.Load(), took)
	}
	requireTask(t, taskNames(restarted), "canonical-tron-live-")
}
