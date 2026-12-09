package runtime_test

import (
	"context"
	"fmt"
	"testing"
	"time"

	chainruntime "github.com/devforth/fiatless/application/backend/internal/chainsync/runtime"
	"github.com/devforth/fiatless/application/backend/internal/chainsync/scan"
	"github.com/devforth/fiatless/application/backend/internal/models"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

// Blocks 1 and 2, the second read in took; with head set, blocks up to it, each read recorded.
type slowSource struct {
	took      time.Duration
	head      uint64
	requested chan uint64
}

func slowBlock(position uint64) scan.BlockEnvelope[stubObservation] {
	return scan.BlockEnvelope[stubObservation]{Position: position, Hash: fmt.Sprintf("0x%064x", position),
		ParentHash: fmt.Sprintf("0x%064x", position-1), BlockTime: time.Now().UTC().Add(-time.Minute)}
}

func (s slowSource) Heads(context.Context) (scan.Heads, error) {
	finalized := scan.Head{Position: 1, Hash: slowBlock(1).Hash}
	head := max(s.head, 2)
	return scan.Heads{Observed: scan.Head{Position: head, Hash: slowBlock(head).Hash}, Finalized: &finalized,
		Safe: &finalized, ObservedAt: time.Now().UTC()}, nil
}

func (s slowSource) Header(_ context.Context, position uint64) (scan.BlockHeader, error) {
	return slowBlock(position).Header(), nil
}

func (s slowSource) Block(ctx context.Context, position uint64) (scan.BlockEnvelope[stubObservation], error) {
	if s.requested != nil {
		s.requested <- position
	}
	if position == 2 && s.took > 0 {
		select {
		case <-time.After(s.took):
		case <-ctx.Done():
			return scan.BlockEnvelope[stubObservation]{}, ctx.Err()
		}
	}
	return slowBlock(position), nil
}

// A stub network whose scanner reads source, its runs drain long and its prefetch prefetch deep.
func composeStub(
	t *testing.T, source slowSource, drain time.Duration, prefetch int,
) (*chainruntime.Bundle[stubObservation], *gorm.DB, uuid.UUID) {
	t.Helper()
	return composeLeasedStub(t, source, drain, prefetch, time.Minute, "")
}

// composeStub's network with its scanner's lease, naming a run cut at it slowerThanLease.
func composeLeasedStub(
	t *testing.T, source slowSource, drain time.Duration, prefetch int, lease time.Duration, slowerThanLease string,
) (*chainruntime.Bundle[stubObservation], *gorm.DB, uuid.UUID) {
	t.Helper()
	return composeSourced(t, scan.Envelopes[stubObservation](source), stubDecoder{}, drain, prefetch, lease,
		slowerThanLease)
}

// A stub network whose scanner reads source through decoder.
func composeSourced(
	t *testing.T, source scan.Source[stubObservation], decoder scan.Decoder[stubObservation], drain time.Duration,
	prefetch int, lease time.Duration, slowerThanLease string,
) (*chainruntime.Bundle[stubObservation], *gorm.DB, uuid.UUID) {
	t.Helper()
	db := testutil.NewPostgresDB(t)
	coinID, chainID, blockchainID := uuid.New(), uuid.New(), uuid.New()
	for _, row := range []any{
		&models.Coin{ID: coinID, Code: "slow-" + coinID.String(), Name: "Slow", Symbol: "SLOW"},
		&models.Chain{ID: chainID, Code: "slow-" + chainID.String(), Name: "Slow", Symbol: "SLOW",
			NativeCoinID: &coinID, IsActive: true},
		&models.Blockchain{ID: blockchainID, ChainID: chainID, Name: "Slow block test", Symbol: "SLOW",
			Network: models.BlockchainNetwork(models.TronTestnetNile)},
	} {
		if err := db.Omit(clause.Associations).Create(row).Error; err != nil {
			t.Fatalf("seed the stub network %T: %v", row, err)
		}
	}
	bundle, err := chainruntime.New(db, chainruntime.Spec[stubObservation]{
		Name: "stub", Label: "Stub", Namespace: stubNamespace,
		References: []string{stubReference}, NativeDecimals: 6,
		Stream: stubStream, Provider: stubProvider, Source: source,
		VerifyIdentity: func(context.Context) error { return nil },
		LoadAssets: func(context.Context) (chainruntime.Assets[stubObservation], error) {
			return chainruntime.Assets[stubObservation]{
				Revision: newestActivatedRevision(t, db, blockchainID), Decoder: decoder,
			}, nil
		},
		SlowerThanLease: slowerThanLease,
	}, chainruntime.Network{BlockchainID: blockchainID, Reference: stubReference}, chainruntime.Config{
		Owner: "stub-slow", RequiredConfirmations: 1, MaxReorgDepth: 8,
		ScannerPollInterval: time.Second, ScannerDrainTimeout: drain,
		ScannerLeaseDuration: lease, ScannerStaleAfter: 5 * time.Minute, LiveDrainMaxSteps: 1,
		LivePrefetchDepth:        prefetch,
		ConfirmationPollInterval: time.Second, ConfirmationTimeout: time.Minute,
		ConfirmationDrainMaxTransactions: 10, WatchdogPollInterval: time.Minute, WatchdogTimeout: time.Minute,
	})
	if err != nil {
		t.Fatalf("compose the stub runtime: %v", err)
	}
	if err := bundle.Provision(t.Context()); err != nil {
		t.Fatalf("provision the stub runtime: %v", err)
	}
	return bundle, db, blockchainID
}

// The runtime's scanners read a block inside their lease, not their run: a block as large as the protocol
// allows may take longer than a run, and without this every run would cut it at the same block.
func TestTheRuntimeReadsABlockSlowerThanItsRunInsideTheLease(t *testing.T) {
	bundle, db, blockchainID := composeStub(t, slowSource{took: 400 * time.Millisecond}, 100*time.Millisecond, 0)
	live := liveTask(t, bundle)
	ctx, cancel := context.WithTimeout(t.Context(), live.Timeout)
	defer cancel()
	if err := live.Do(ctx); err != nil {
		t.Fatalf("a run whose block took longer than the run: %v", err)
	}
	var next int64
	if err := db.Raw(`SELECT next_position FROM chain_sync_checkpoints WHERE blockchain_id = ?`, blockchainID).
		Row().Scan(&next); err != nil {
		t.Fatal(err)
	}
	if next != 3 {
		t.Fatalf("next_position %d after a 400 ms block in a 100 ms run, want 3", next)
	}
}

// The runtime keeps its configured number of blocks read ahead of the step that needs them.
func TestTheRuntimeReadsItsPrefetchDepthAhead(t *testing.T) {
	requested := make(chan uint64, 16)
	bundle, _, _ := composeStub(t, slowSource{head: 6, requested: requested}, time.Minute, 2)
	if err := liveTask(t, bundle).Do(t.Context()); err != nil {
		t.Fatal(err)
	}
	seen := map[uint64]bool{}
	deadline := time.After(2 * time.Second)
	for !seen[3] || !seen[4] {
		select {
		case position := <-requested:
			seen[position] = true
		case <-deadline:
			t.Fatalf("after block 2 the runtime read %v ahead, want 3 and 4", seen)
		}
	}
	time.Sleep(50 * time.Millisecond)
	for len(requested) > 0 {
		seen[<-requested] = true
	}
	if seen[5] {
		t.Fatalf("a prefetch depth of 2 read %v", seen)
	}
}
