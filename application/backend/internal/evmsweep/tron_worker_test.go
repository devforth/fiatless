package evmsweep

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type stubTronBroadcaster struct {
	accepted bool
	code     string
	err      error
	calls    int
	lastWire []byte
}

func (s *stubTronBroadcaster) BroadcastRaw(
	_ context.Context, wire []byte,
) (bool, string, error) {
	s.calls++
	s.lastWire = append([]byte(nil), wire...)
	return s.accepted, s.code, s.err
}

// tronNodeTestReference is Tron mainnet's CAIP-2 reference.
const tronNodeTestReference = "0x2b6653dc"

// validationOnlyStores' handles must never run a query; the empty Tron keyring passes the resolver guard.
func validationOnlyStores(t *testing.T) (*Store, *ExecutionStore) {
	t.Helper()
	return &Store{db: &gorm.DB{}},
		&ExecutionStore{db: &gorm.DB{}, tronResolver: tronSweepKeyring{}}
}

func tronWorkerFixture(t *testing.T) (*TronSweepWorker, *stubTronBroadcaster) {
	t.Helper()
	store, executions := validationOnlyStores(t)
	blockchainID := uuid.New()
	node := stubTronNode{reference: tronNodeTestReference}
	observation, err := NewTronObservationNetwork(
		blockchainID, tronNodeTestReference, "tron-sweep-grpc", node,
	)
	if err != nil {
		t.Fatalf("build an observation network: %v", err)
	}
	planning, err := NewTronPlanningNetwork(
		blockchainID, tronNodeTestReference, "tron-sweep-grpc", node,
		TronFeePolicyDigest(),
	)
	if err != nil {
		t.Fatalf("build a planning network: %v", err)
	}
	broadcaster := &stubTronBroadcaster{accepted: true, code: "SUCCESS"}
	worker, err := NewTronSweepWorker(
		store, executions, observation, planning, broadcaster,
		TronSweepWorkerConfig{
			Owner: "tron-sweep-test", LeaseDuration: 2 * time.Minute,
			PlanningPageSize: 100, NodeTimeout: 20 * time.Second,
			BroadcastTimeout: 45 * time.Second,
		},
	)
	if err != nil {
		t.Fatalf("build a Tron sweep worker: %v", err)
	}
	return worker, broadcaster
}

// stubLane's money methods panic: a test that reaches one has already failed.
type stubLane struct{ namespace string }

func (l stubLane) Namespace() string                 { return l.namespace }
func (l stubLane) Standards() []models.AssetStandard { return nil }

func (l stubLane) reserve(context.Context, sweepReservationCandidate) error {
	panic("stubLane.reserve must never run")
}

func (l stubLane) prepare(
	context.Context, PreparationLease,
) (*PreparedSweepAttempt, error) {
	panic("stubLane.prepare must never run")
}

func (l stubLane) broadcast(context.Context, []byte, string) (string, error) {
	panic("stubLane.broadcast must never run")
}

// validChainWorkerConfig passes every other bound, so only the namespace check can refuse.
var validChainWorkerConfig = WorkerConfig{
	Owner: "chain-sweep-test", LeaseDuration: 2 * time.Minute,
	PlanningPageSize: 10, NodeTimeout: 5 * time.Second,
	BroadcastTimeout: 3 * time.Second,
}

func TestChainSweepWorkerRefusesAMismatchedLane(t *testing.T) {
	t.Parallel()
	store, executions := validationOnlyStores(t)
	_, err := newChainSweepWorker(
		store, executions, TronProfile, uuid.New(),
		stubLane{namespace: XRPLProfile.Namespace}, validChainWorkerConfig,
	)
	if err == nil {
		t.Fatal("a worker accepted a lane from a different chain")
	}
	if !errors.Is(err, ErrInvalidSweepWorker) {
		t.Fatalf("got %v, want ErrInvalidSweepWorker", err)
	}
}

func TestChainSweepWorkerAcceptsItsOwnLane(t *testing.T) {
	t.Parallel()
	store, executions := validationOnlyStores(t)
	if _, err := newChainSweepWorker(
		store, executions, TronProfile, uuid.New(),
		stubLane{namespace: TronProfile.Namespace}, validChainWorkerConfig,
	); err != nil {
		t.Fatalf("matching lane must be accepted: %v", err)
	}
}

// ProcessNext's check after a claim; ErrPolicyDrift, not nil, proves a lease was claimed and refused.
func TestAChainSweepWorkerRefusesALeaseFromAnotherFamily(t *testing.T) {
	t.Parallel()
	fixture := newTronSweepFixture(t)
	fixture.sweepToReservation(t)

	// Construction is legitimate (lane and profile agree), so only the claimed lease reveals the mismatch.
	foreign, err := newChainSweepWorker(
		fixture.store, fixture.executions, XRPLProfile, fixture.blockchainID,
		stubLane{namespace: XRPLProfile.Namespace}, validChainWorkerConfig,
	)
	if err != nil {
		t.Fatalf("build the foreign-family worker: %v", err)
	}
	if err := foreign.ProcessNext(context.Background()); !errors.Is(err, ErrPolicyDrift) {
		t.Fatalf("an XRPL worker accepted a Tron lease: %v", err)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_signed_transaction_intents
		 WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("the refused lease still produced %d signed intents", got)
	}
}

// Otherwise the lane would claim Tron leases and refuse every signature, sweeping nothing.
func TestTronSweepWorkerRefusesAStoreWithoutATronResolver(t *testing.T) {
	t.Parallel()
	store, executions := validationOnlyStores(t)
	foreign := &ExecutionStore{db: executions.db}
	blockchainID := uuid.New()
	node := stubTronNode{reference: tronNodeTestReference}
	observation, err := NewTronObservationNetwork(
		blockchainID, tronNodeTestReference, "tron-sweep-grpc", node,
	)
	if err != nil {
		t.Fatalf("build an observation network: %v", err)
	}
	planning, err := NewTronPlanningNetwork(
		blockchainID, tronNodeTestReference, "tron-sweep-grpc", node,
		TronFeePolicyDigest(),
	)
	if err != nil {
		t.Fatalf("build a planning network: %v", err)
	}
	config := TronSweepWorkerConfig{
		Owner: "tron-sweep-test", LeaseDuration: 2 * time.Minute,
		PlanningPageSize: 100, NodeTimeout: 20 * time.Second,
		BroadcastTimeout: 45 * time.Second,
	}
	if _, err := NewTronSweepWorker(
		store, foreign, observation, planning, &stubTronBroadcaster{}, config,
	); !errors.Is(err, ErrInvalidSweepWorker) {
		t.Fatalf("a store with no Tron resolver was accepted: %v", err)
	}
	if _, err := NewTronSweepWorker(
		store, executions, observation, planning, &stubTronBroadcaster{}, config,
	); err != nil {
		t.Fatalf("the same composition with a Tron resolver was refused: %v", err)
	}
}

// Observing one network and quoting another would pin the wrong chain's price into an immutable plan.
func TestTronSweepWorkerRefusesMismatchedNetworks(t *testing.T) {
	t.Parallel()
	node := stubTronNode{reference: tronNodeTestReference}
	config := TronSweepWorkerConfig{
		Owner: "tron-sweep-test", LeaseDuration: 2 * time.Minute,
		PlanningPageSize: 100, NodeTimeout: 20 * time.Second,
		BroadcastTimeout: 45 * time.Second,
	}
	left, right := uuid.New(), uuid.New()

	observation, err := NewTronObservationNetwork(
		left, tronNodeTestReference, "tron-sweep-grpc", node,
	)
	if err != nil {
		t.Fatalf("build an observation network: %v", err)
	}
	planning, err := NewTronPlanningNetwork(
		right, tronNodeTestReference, "tron-sweep-grpc", node, TronFeePolicyDigest(),
	)
	if err != nil {
		t.Fatalf("build a planning network: %v", err)
	}
	store, executions := validationOnlyStores(t)
	if _, err := NewTronSweepWorker(
		store, executions, observation, planning, &stubTronBroadcaster{}, config,
	); !errors.Is(err, ErrInvalidSweepWorker) {
		t.Fatalf("two different blockchains were composed into one worker: %v", err)
	}

	// The provider label must agree too: audits read it to tell which component wrote a row.
	mismatchedProvider, err := NewTronPlanningNetwork(
		left, tronNodeTestReference, "other-provider", node, TronFeePolicyDigest(),
	)
	if err != nil {
		t.Fatalf("build a planning network: %v", err)
	}
	if _, err := NewTronSweepWorker(
		store, executions, observation, mismatchedProvider, &stubTronBroadcaster{}, config,
	); !errors.Is(err, ErrInvalidSweepWorker) {
		t.Fatalf("two different providers were composed into one worker: %v", err)
	}
}

// A timeout that outlives the lease lets the write land on an expired lease after the key was used.
func TestTronSweepWorkerRefusesTimeoutsThatOutliveTheLease(t *testing.T) {
	t.Parallel()
	store, executions := validationOnlyStores(t)
	blockchainID := uuid.New()
	node := stubTronNode{reference: tronNodeTestReference}
	observation, _ := NewTronObservationNetwork(
		blockchainID, tronNodeTestReference, "tron-sweep-grpc", node,
	)
	planning, _ := NewTronPlanningNetwork(
		blockchainID, tronNodeTestReference, "tron-sweep-grpc", node,
		TronFeePolicyDigest(),
	)

	for name, config := range map[string]TronSweepWorkerConfig{
		"node timeout equals the lease": {
			Owner: "w", LeaseDuration: time.Minute, PlanningPageSize: 10,
			NodeTimeout: time.Minute, BroadcastTimeout: time.Second,
		},
		"broadcast timeout beyond the lease": {
			Owner: "w", LeaseDuration: time.Minute, PlanningPageSize: 10,
			NodeTimeout: time.Second, BroadcastTimeout: 2 * time.Minute,
		},
		"lease beyond the execution ceiling": {
			Owner: "w", LeaseDuration: time.Hour, PlanningPageSize: 10,
			NodeTimeout: time.Second, BroadcastTimeout: time.Second,
		},
		"no owner": {
			LeaseDuration: time.Minute, PlanningPageSize: 10,
			NodeTimeout: time.Second, BroadcastTimeout: time.Second,
		},
		"page size beyond the planning ceiling": {
			Owner: "w", LeaseDuration: time.Minute, PlanningPageSize: 100_000,
			NodeTimeout: time.Second, BroadcastTimeout: time.Second,
		},
	} {
		if _, err := NewTronSweepWorker(
			store, executions, observation, planning, &stubTronBroadcaster{}, config,
		); !errors.Is(err, ErrInvalidSweepWorker) {
			t.Fatalf("%s was accepted: %v", name, err)
		}
	}
}

// Tron's broadcast reply carries a result code, not a transaction id.
func TestTronBroadcastReturnsOurOwnHash(t *testing.T) {
	t.Parallel()
	worker, broadcaster := tronWorkerFixture(t)
	wire := []byte{0x0a, 0x02, 0x03}
	hash := "0x" + strings.Repeat("ab", 32)

	returned, err := worker.broadcastTronSweep(t.Context(), wire, hash)
	if err != nil {
		t.Fatalf("an accepted broadcast returned an error: %v", err)
	}
	if returned != hash {
		t.Fatalf("broadcast returned %q, want the intent hash %q", returned, hash)
	}
	if broadcaster.calls != 1 {
		t.Fatalf("the node was called %d times, want 1", broadcaster.calls)
	}
	if string(broadcaster.lastWire) != string(wire) {
		t.Fatal("the broadcaster did not receive the exact bytes")
	}
}

// Tron refuses a duplicate with DUP_TRANSACTION_ERROR although it was accepted, so a refusal stays ambiguous.
func TestTronBroadcastTreatsARefusalAsAmbiguous(t *testing.T) {
	t.Parallel()
	worker, broadcaster := tronWorkerFixture(t)
	broadcaster.accepted, broadcaster.code = false, "DUP_TRANSACTION_ERROR"

	returned, err := worker.broadcastTronSweep(
		t.Context(), []byte{0x01}, "0x"+strings.Repeat("cd", 32),
	)
	if !errors.Is(err, ErrTronSweepBroadcastRefused) {
		t.Fatalf("a node refusal gave %v, want ErrTronSweepBroadcastRefused", err)
	}
	if returned != "" {
		t.Fatalf("a refused broadcast returned the hash %q", returned)
	}
	if !strings.Contains(err.Error(), "DUP_TRANSACTION_ERROR") {
		t.Fatalf("the refusal lost the node's code: %v", err)
	}

	// A transport error is never a rejection: the bytes may have reached a node.
	broadcaster.accepted, broadcaster.err = false, errors.New("connection reset")
	if _, err := worker.broadcastTronSweep(
		t.Context(), []byte{0x01}, "0x"+strings.Repeat("cd", 32),
	); err == nil {
		t.Fatal("a transport failure was reported as success")
	}
}

// The token is the idempotency key: racing workers must issue the same command for one item.
func TestSweepReservationTokensAreDerivedFromTheItemAndFamily(t *testing.T) {
	t.Parallel()
	item := uuid.New()
	tron := &chainSweepWorker{lane: stubLane{namespace: TronProfile.Namespace}}
	if tron.reservationToken(item) != tron.reservationToken(item) {
		t.Fatal("the reservation token is not a function of the item")
	}
	if tron.reservationToken(item) == tron.reservationToken(uuid.New()) {
		t.Fatal("two different items derived the same reservation token")
	}
	if tron.reservationToken(item) == uuid.Nil {
		t.Fatal("the reservation token derived to the nil UUID")
	}
	if tron.reservationToken(item) == nativePlanID(item, item) {
		t.Fatal("the reservation token collides with a plan id")
	}
	// Pinned literally: a changed salt makes every in-flight reservation stop replaying.
	for namespace, salt := range map[string]string{
		TronProfile.Namespace:   "tron-sweep-reservation:1",
		SolanaProfile.Namespace: "solana-sweep-reservation:1",
		XRPLProfile.Namespace:   "xrpl-sweep-reservation:1",
	} {
		worker := &chainSweepWorker{lane: stubLane{namespace: namespace}}
		if worker.reservationToken(item) != sweepReservationToken(item, salt) {
			t.Fatalf("the %s reservation salt drifted from %q", namespace, salt)
		}
	}
}

// Tasks and TaskNames must match, or ValidateTasks fails at boot.
func TestTronSweepTaskNamesCoverEveryTask(t *testing.T) {
	t.Parallel()
	worker, _ := tronWorkerFixture(t)
	config := TronSweepTaskConfig{PollInterval: time.Minute}
	scheduled := worker.Tasks(config)
	names := worker.TaskNames(config)
	if len(scheduled) != len(names) {
		t.Fatalf("scheduled %d tasks, named %d", len(scheduled), len(names))
	}
	named := make(map[string]struct{}, len(names))
	for _, name := range names {
		named[name] = struct{}{}
	}
	for _, task := range scheduled {
		if _, ok := named[task.Name]; !ok {
			t.Fatalf("task %q is scheduled but not named", task.Name)
		}
		if task.Do == nil {
			t.Fatalf("task %q has no work function", task.Name)
		}
		if task.Timeout <= 0 {
			t.Fatalf("task %q has no timeout", task.Name)
		}
		if task.CycleDelay == nil || *task.CycleDelay <= 0 {
			t.Fatalf("task %q has no cycle delay", task.Name)
		}
	}
	// Without the expiry loop a wedged fee hold is never released, and nothing logs an error.
	if _, ok := named["canonical-tron-sweep-expiry"]; !ok {
		t.Fatal("the expiry task is not in the name list")
	}
}

// A hand-set digest would not move when the byte estimates change.
func TestTronFeePolicyDigestTracksTheFeeModel(t *testing.T) {
	t.Parallel()
	digest := TronFeePolicyDigest()
	if !matchesPOSIX(`^sha256:[0-9a-f]{64}$`, digest) {
		t.Fatalf("the fee policy digest is not in the schema's shape: %q", digest)
	}
	if digest != TronFeePolicyDigest() {
		t.Fatal("the fee policy digest is not stable across calls")
	}
	if !strings.Contains(
		tronFeePolicyDigestInput(tronNativeTransferBytes, tronTRC20TransferBytes),
		"native_bytes=320",
	) {
		t.Fatal("the digest input does not carry the native byte estimate")
	}
	if tronFeePolicyDigestInput(320, 400) == tronFeePolicyDigestInput(321, 400) {
		t.Fatal("changing the native byte estimate did not change the digest input")
	}
}

// The scanner past the count at the planning claim, or falling past it inside the claim after its gate passed: a chain
// lane's planning tick names the wait and fails nothing, and no session keeps a claim.
func TestAChainPlanningTickTheScannerHoldsBackIsNamedNotFailed(t *testing.T) {
	fixture := newTronSweepFixture(t)
	ctx := context.Background()
	if err := fixture.worker.QueueSessions(ctx); err != nil {
		t.Fatal(err)
	}
	const lag = 100000
	behind := `UPDATE chain_sync_checkpoints SET scanner_lag = 100000, observed_position = next_position - 1 + 100000
		WHERE blockchain_id = '` + fixture.blockchainID.String() + `'`
	named := `msg="sweep planning waits for the scanner; the next tick plans" namespace=tron`
	claimed := `SELECT count(*) FROM evm_sweep_sessions
		WHERE blockchain_id = ? AND (status <> 'queued' OR attempt_count <> 0)`
	if due := fixture.scalar(t, `SELECT count(*) FROM evm_sweep_sessions WHERE blockchain_id = ? AND status = 'queued'`,
		fixture.blockchainID); due == 0 {
		t.Fatal("no session is due, so no tick is held back")
	}

	logs := captureWorkerLog(t)
	if err := fixture.db.Exec(behind).Error; err != nil {
		t.Fatal(err)
	}
	if err := fixture.worker.PlanNext(ctx); err != nil || fixture.scalar(t, claimed, fixture.blockchainID) != 0 ||
		!strings.Contains(logs.String(), named) {
		t.Fatalf("a tick the claim's gate held back returned %v, want nil, nothing claimed and %q:\n%s",
			err, named, logs.String())
	}

	logs.Reset()
	if err := fixture.db.Exec(`UPDATE chain_sync_checkpoints SET scanner_lag = 0, observed_position = next_position - 1
		WHERE blockchain_id = ?`, fixture.blockchainID).Error; err != nil {
		t.Fatal(err)
	}
	// Inside the claim's transaction, after its locked check: it commits with the claim.
	for _, statement := range []string{
		`CREATE FUNCTION public.fall_behind_on_claim() RETURNS trigger LANGUAGE plpgsql SECURITY DEFINER
		SET search_path = public AS $$ BEGIN ` + behind + `; RETURN NEW; END $$`,
		`CREATE TRIGGER fall_behind_on_claim AFTER UPDATE OF status ON evm_sweep_sessions
		FOR EACH ROW WHEN (OLD.status = 'queued' AND NEW.status = 'planning')
		EXECUTE FUNCTION public.fall_behind_on_claim()`,
	} {
		if err := fixture.db.Exec(statement).Error; err != nil {
			t.Fatal(err)
		}
	}
	err := fixture.worker.PlanNext(ctx)
	if dropErr := fixture.db.Exec(`DROP TRIGGER fall_behind_on_claim ON evm_sweep_sessions`).Error; dropErr != nil {
		t.Fatal(dropErr)
	}
	if fell := fixture.scalar(t, `SELECT scanner_lag FROM chain_sync_checkpoints WHERE blockchain_id = ?`,
		fixture.blockchainID); fell != lag {
		t.Fatalf("the claim did not fall behind (scanner_lag %d), so its page was never held back", fell)
	}
	if err != nil || fixture.scalar(t, claimed, fixture.blockchainID) != 0 || !strings.Contains(logs.String(), named) {
		t.Fatalf("a page the scanner held back returned %v, want nil, its claim refunded and %q:\n%s",
			err, named, logs.String())
	}
}
