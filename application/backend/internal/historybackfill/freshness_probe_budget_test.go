package historybackfill_test

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/repositories/repositoriestest"
	"github.com/devforth/fiatless/application/backend/internal/testutil"
)

// The first call waits for release; every call counts.
type heldProbe struct {
	once     sync.Once
	entered  chan struct{}
	released chan struct{}
	mu       sync.Mutex
	calls    int
}

func (p *heldProbe) Fresh(ctx context.Context, _ string, _ int64) error {
	p.mu.Lock()
	p.calls++
	p.mu.Unlock()
	first := false
	p.once.Do(func() { first = true; close(p.entered) })
	if first {
		select {
		case <-p.released:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// B4: a hundred POST /wallets while the freshness probe waits on the node, then one pass certifies them all; no
// creation waits on the probe, because the pass holds no lock across a node call.
func TestAHundredCreatesNeverWaitOnTheFreshnessProbe(t *testing.T) {
	testutil.Budget(t)
	const createBudget, passBudget = 10 * time.Second, 5 * time.Second
	fixture := newHistoryActivationFixture(t)
	testutil.MustExec(t, fixture.db, `UPDATE wallet_meta SET last_index = 1 WHERE blockchain_id = ?`, fixture.blockchainID)
	probe := &heldProbe{entered: make(chan struct{}), released: make(chan struct{})}
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(historybackfill.EnrollmentPlan{
		BlockchainID: fixture.blockchainID, CheckpointStream: "live:evm:canonical:v1",
		CheckpointMaxAge: time.Minute, MaxAttempts: 4, Freshness: probe,
	})
	if err != nil {
		t.Fatal(err)
	}
	pass := make(chan error, 1)
	go func() {
		_, err := enqueuer.EnqueueExistingWallets(context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 100)
		pass <- err
	}()
	select {
	case <-probe.entered:
	case <-time.After(passBudget):
		t.Fatal("the pass never asked the node about the fixture's wallet")
	}

	store := repositoriestest.NewExternalStore(t, fixture.db, fixture.blockchainID)
	started := time.Now()
	for customer := 0; customer < 100; customer++ {
		label := fmt.Sprintf("probe-burst-%d-%s", customer, uuid.NewString())
		if created, err := store.CreateDepositWallet(context.Background(), repositoriestest.ExternalClaim(label),
			repositoriestest.CreationParams(fixture.blockchainID, fixture.assetID, label)); err != nil || created.StatusCode != 201 {
			t.Fatalf("create wallet %d while the probe waits = %+v, %v", customer, created, err)
		}
	}
	if took := time.Since(started); took > createBudget {
		t.Fatalf("a hundred POST /wallets took %s while the probe waited, over the budget %s", took, createBudget)
	}
	close(probe.released)
	if err := <-pass; err != nil {
		t.Fatalf("the held pass: %v", err)
	}

	started = time.Now()
	result, err := enqueuer.EnqueueExistingWallets(context.Background(), fixture.db, []uuid.UUID{fixture.blockchainID}, 100)
	if err != nil || result.Processed != 100 || result.Remaining != 0 {
		t.Fatalf("one pass over the hundred new wallets = %+v, %v; want all hundred certified", result, err)
	}
	if took := time.Since(started); took > passBudget {
		t.Fatalf("certifying a hundred wallets took %s, over the budget %s", took, passBudget)
	}
	var jobs int64
	if err := fixture.db.Raw(`SELECT count(*) FROM history_backfill_jobs WHERE blockchain_id = ?`,
		fixture.blockchainID).Scan(&jobs).Error; err != nil || jobs != 0 {
		t.Fatalf("the probe queued %d history jobs (%v), want none", jobs, err)
	}
}
