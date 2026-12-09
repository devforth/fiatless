package chains

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	tronruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/tron/runtime"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"google.golang.org/grpc"
)

// A restart reads the genesis block, the block the scanner stopped at, the node's flags, then the head its plan check
// reads: a node silent after genesis composes, in the mode it had.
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
	if took := time.Since(started); asked.Load() != 4 || took < 3*scan.ProvisionReadTimeout {
		t.Fatalf("asked %d times in %s, want the genesis read and bounded reads of the stored block, the flags and "+
			"the plan check's head", asked.Load(), took)
	}
	requireTask(t, taskNames(restarted), "canonical-tron-live-")
	requireGaps(t, restarted, "vm.supportConstant is unconfirmed")
}
