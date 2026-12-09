package historybackfill_test

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/devforth/fiatless/application/backend/internal/historybackfill"
	"github.com/devforth/fiatless/application/backend/internal/testutil"

	"github.com/google/uuid"
)

// verdicts by address; a nil entry is fresh. block, when set, holds each call until it is closed.
type scriptedProbe struct {
	mu       sync.Mutex
	verdicts map[string]error
	asked    []string
	entered  chan string
	block    chan struct{}
}

func (p *scriptedProbe) Fresh(ctx context.Context, address string, floor int64) error {
	p.mu.Lock()
	p.asked = append(p.asked, address)
	verdict := p.verdicts[address]
	p.mu.Unlock()
	if p.entered != nil {
		p.entered <- address
	}
	if p.block != nil {
		select {
		case <-p.block:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if floor <= 0 {
		return errors.New("probed below a real floor")
	}
	return verdict
}

func (f *enrollmentFixture) probedEnqueuer(t *testing.T, probe historybackfill.FreshnessProbe) *historybackfill.EnrollmentEnqueuer {
	t.Helper()
	enqueuer, err := historybackfill.NewEnrollmentEnqueuer(historybackfill.EnrollmentPlan{
		BlockchainID: f.blockchainID, CheckpointStream: "live:evm:canonical:v1",
		CheckpointMaxAge: time.Minute, MaxAttempts: 4, Freshness: probe,
	})
	if err != nil {
		t.Fatalf("construct a probe-only enqueuer: %v", err)
	}
	return enqueuer
}

func (f *enrollmentFixture) address(t *testing.T, walletID uuid.UUID) string {
	t.Helper()
	var address string
	if err := f.db.Raw(`SELECT address FROM deposit_wallets WHERE id = ?`, walletID).Scan(&address).Error; err != nil {
		t.Fatal(err)
	}
	return address
}

// The probe's verdict lands on the wallet with no job: fresh completes it, used before fails it by name.
func TestTheFreshnessPassCertifiesOrRefusesWithoutAJob(t *testing.T) {
	t.Parallel()
	f := newEnrollmentFixture(t)
	fresh := f.seedWallet(t, "fresh", time.Now().UTC(), 1)
	used := f.seedWallet(t, "used", time.Now().UTC(), 1)
	for _, wallet := range []uuid.UUID{fresh, used} {
		testutil.SetCreationFloor(t, f.db, wallet)
	}
	probe := &scriptedProbe{verdicts: map[string]error{
		f.address(t, used): historybackfill.UsedBefore(errors.New("activity at the floor")),
	}}
	result, err := f.probedEnqueuer(t, probe).EnqueueExistingWallets(
		context.Background(), f.db, []uuid.UUID{f.blockchainID}, 10)
	// The refusal is the wallet's outcome, not the task's failure.
	if err != nil || result.Processed != 1 {
		t.Fatalf("pass = %+v, %v; want one certified and no task error", result, err)
	}
	if state := f.state(t, fresh); state.SyncStatus != "completed" || state.Jobs != 0 {
		t.Fatalf("the fresh wallet = %+v, want completed with no job", state)
	}
	state := f.state(t, used)
	if state.SyncStatus != "failed" || state.FailureCode == nil || *state.FailureCode != historybackfill.UsedBeforeCode ||
		state.FailureMessage == nil || *state.FailureMessage == "" || state.Jobs != 0 {
		t.Fatalf("the used wallet = %+v, want failed as used before, named, with no job", state)
	}
	// Settled once: the next pass asks the node nothing.
	asked := len(probe.asked)
	if _, err := f.probedEnqueuer(t, probe).EnqueueExistingWallets(
		context.Background(), f.db, []uuid.UUID{f.blockchainID}, 10); err != nil || len(probe.asked) != asked {
		t.Fatalf("a second pass asked the node %d more times (%v), want none", len(probe.asked)-asked, err)
	}
}

// A wallet with no creation floor is never asked about: there is no point to judge it fresh at.
func TestAWalletWithNoFloorIsUsedBeforeWithoutAskingTheNode(t *testing.T) {
	t.Parallel()
	f := newEnrollmentFixture(t)
	floorless := f.seedWallet(t, "floorless", time.Now().UTC(), 1)
	// A clamped read of no checkpoint writes 0, genesis: no point either.
	clamped := f.seedWallet(t, "clamped", time.Now().UTC(), 1)
	testutil.MustExec(t, f.db, `UPDATE deposit_wallets SET history_floor_position = 0 WHERE id = ?`, clamped)
	probe := &scriptedProbe{}
	_, _ = f.probedEnqueuer(t, probe).EnqueueExistingWallets(context.Background(), f.db, []uuid.UUID{f.blockchainID}, 10)
	for _, wallet := range []uuid.UUID{floorless, clamped} {
		if state := f.state(t, wallet); state.SyncStatus != "failed" || state.FailureCode == nil ||
			*state.FailureCode != historybackfill.UsedBeforeCode || len(probe.asked) != 0 {
			t.Fatalf("a wallet with no usable floor = %+v after %d probes, want used before and none", state, len(probe.asked))
		}
	}
}

// A node that cannot answer spends nothing, names itself in the pass's error and stops the network's pass.
func TestAProbeThatWaitsSpendsNothingAndStopsThePass(t *testing.T) {
	t.Parallel()
	f := newEnrollmentFixture(t)
	first := f.seedWallet(t, "first", time.Now().UTC().Add(-time.Minute), 1)
	second := f.seedWallet(t, "second", time.Now().UTC(), 1)
	for _, wallet := range []uuid.UUID{first, second} {
		testutil.SetCreationFloor(t, f.db, wallet)
	}
	waiting := historybackfill.BackPressure("history_test_node_unavailable", errors.New("no answer"))
	probe := &scriptedProbe{verdicts: map[string]error{f.address(t, first): waiting, f.address(t, second): waiting}}
	var passErr error
	for range 3 {
		_, passErr = f.probedEnqueuer(t, probe).EnqueueExistingWallets(context.Background(), f.db, []uuid.UUID{f.blockchainID}, 10)
	}
	state := f.state(t, first)
	if state.SyncStatus != "pending" || state.Attempts != 0 || passErr == nil ||
		!strings.Contains(passErr.Error(), "history_test_node_unavailable") {
		t.Fatalf("the waited wallet = %+v after a pass that failed with %v, want pending, charged nothing, its wait named",
			state, passErr)
	}
	if len(probe.asked) != 3 {
		t.Fatalf("three passes asked the node %d times, want once each: a waiting node answers no other wallet", len(probe.asked))
	}
}

// No lock is held across the node call: the wallet's row and a new wallet are written while the probe waits on it.
func TestTheFreshnessProbeHoldsNoLockWhileTheNodeAnswers(t *testing.T) {
	t.Parallel()
	f := newEnrollmentFixture(t)
	wallet := f.seedWallet(t, "held", time.Now().UTC(), 1)
	testutil.SetCreationFloor(t, f.db, wallet)
	probe := &scriptedProbe{entered: make(chan string, 1), block: make(chan struct{})}
	pass := make(chan error, 1)
	go func() {
		_, err := f.probedEnqueuer(t, probe).EnqueueExistingWallets(
			context.Background(), f.db, []uuid.UUID{f.blockchainID}, 10)
		pass <- err
	}()
	select {
	case <-probe.entered:
	case <-time.After(10 * time.Second):
		t.Fatal("the pass never asked the node")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if err := f.db.WithContext(ctx).Exec(`
		UPDATE deposit_wallets SET updated_at = clock_timestamp() WHERE id = ? AND status = 'active'
	`, wallet).Error; err != nil {
		t.Fatalf("the probed wallet's row was locked across the node call: %v", err)
	}
	if err := f.db.WithContext(ctx).Exec(
		`SELECT 1 FROM chain_sync_checkpoints WHERE blockchain_id = ? FOR NO KEY UPDATE NOWAIT`, f.blockchainID,
	).Error; err != nil {
		t.Fatalf("the checkpoint was locked across the node call: %v", err)
	}
	another := f.seedWallet(t, "created-meanwhile", time.Now().UTC(), 1)
	close(probe.block)
	if err := <-pass; err != nil {
		t.Fatalf("pass: %v", err)
	}
	if state := f.state(t, wallet); state.SyncStatus != "completed" {
		t.Fatalf("the probed wallet = %+v, want completed once the node answered", state)
	}
	if state := f.state(t, another); state.SyncStatus != "pending" {
		t.Fatalf("a wallet created during the probe = %+v, want pending for the next pass", state)
	}
}
