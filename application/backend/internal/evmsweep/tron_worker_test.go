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

// tronNodeTestReference is Tron mainnet's CAIP-2 reference, the genesis block's
// hash prefix.
const tronNodeTestReference = "0x2b6653dc"

// validationOnlyStores returns stores whose handles are non-nil and MUST NOT be
// used for a query. The execution store carries an empty Tron keyring so the
// Tron worker's resolver guard admits it; a Solana or XRPL test swaps in its
// own resolver.
//
// The tests below exercise constructor argument validation, which happens before
// any statement runs, so a real database would add a container to a package that
// currently runs in milliseconds and would test nothing extra. Anything that
// actually reads or writes belongs in internal/repositories, against Postgres.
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

// stubLane is the minimal chainLane fake used to prove that the shared worker
// itself -- not just its three per-chain callers -- refuses a lane from
// another chain, both at construction and against a claimed lease. Its
// reserve/prepare/broadcast methods panic because no test using it may ever
// reach a money decision: reaching one IS the failure.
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

// validChainWorkerConfig clears every bound newChainSweepWorker enforces, so
// the two tests below isolate the one thing they are named for -- the
// namespace check -- rather than an incidentally empty config. (A zero-value
// WorkerConfig fails LeaseDuration/Owner validation regardless of namespace,
// which would make TestChainSweepWorkerAcceptsItsOwnLane fail for the wrong
// reason.)
var validChainWorkerConfig = WorkerConfig{
	Owner: "chain-sweep-test", LeaseDuration: 2 * time.Minute,
	PlanningPageSize: 10, NodeTimeout: 5 * time.Second,
	BroadcastTimeout: 3 * time.Second,
}

// TestChainSweepWorkerRefusesAMismatchedLane proves newChainSweepWorker itself
// refuses a lane from another chain. Each per-chain constructor validated its
// own namespace in a dedicated block; one generic constructor must keep that
// refusal, or a Solana worker could drive the XRPL lane and sign against the
// wrong reserve.
func TestChainSweepWorkerRefusesAMismatchedLane(t *testing.T) {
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

// TestChainSweepWorkerAcceptsItsOwnLane is the non-vacuity check for the test
// above: a lane whose namespace matches the profile must be accepted.
func TestChainSweepWorkerAcceptsItsOwnLane(t *testing.T) {
	store, executions := validationOnlyStores(t)
	if _, err := newChainSweepWorker(
		store, executions, TronProfile, uuid.New(),
		stubLane{namespace: TronProfile.Namespace}, validChainWorkerConfig,
	); err != nil {
		t.Fatalf("matching lane must be accepted: %v", err)
	}
}

// TestAChainSweepWorkerRefusesALeaseFromAnotherFamily covers the SECOND
// namespace check, the one inside the shared ProcessNext.
//
// It is a different guard from the constructor's: this one fires after a lease
// has already been claimed and is held by this worker, which is what a
// blockchain changing family underneath a running deployment looks like.
// Signing there would spend with the wrong chain's key.
//
// It was measured VACUOUS before this test existed. Mutating the comparison to
// `false && lease.Namespace != w.lane.Namespace()` left all 392 tests green,
// so the only thing between a re-pointed blockchain and a wrong-key signature
// was a line no test ever executed.
//
// Returning ErrPolicyDrift rather than nil is the positive half: ProcessNext
// swallows ErrNoPreparation and returns nil, so a lane with no work in it
// cannot satisfy this assertion -- a lease really was claimed and refused.
func TestAChainSweepWorkerRefusesALeaseFromAnotherFamily(t *testing.T) {
	fixture := newTronSweepFixture(t)
	fixture.sweepToReservation(t)

	// A worker labelled XRPL pointed at the blockchain holding a claimable Tron
	// preparation. Construction is legitimate -- the lane and the profile agree
	// -- so only the claimed lease can reveal the mismatch.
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

// TestTronSweepWorkerRefusesAStoreWithoutATronResolver mirrors the Solana and
// XRPL guards: an execution store built for another family would take Tron
// leases and refuse every signature, a lane that consolidates nothing.
func TestTronSweepWorkerRefusesAStoreWithoutATronResolver(t *testing.T) {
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

// TestTronSweepWorkerRefusesMismatchedNetworks proves the three network views
// must describe the same chain.
//
// They are separate values so each can be built where its own evidence lives,
// which means nothing structural stops them disagreeing. A worker that observed
// one network and quoted against another would price a sweep on the wrong
// chain's governance parameters and pin that price into an immutable plan.
func TestTronSweepWorkerRefusesMismatchedNetworks(t *testing.T) {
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

	// The same must hold for the provider label, which is what an audit reads to
	// tell which component produced a row.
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

// TestTronSweepWorkerRefusesTimeoutsThatOutliveTheLease covers the bound that is
// easy to misconfigure and expensive to get wrong.
//
// Every node call happens inside the lease, and the write that follows needs the
// lease still valid. A timeout at or beyond the lease means the call can consume
// the whole window and the signature then lands against an expired lease — which
// the database refuses, after the signing key has already been used.
func TestTronSweepWorkerRefusesTimeoutsThatOutliveTheLease(t *testing.T) {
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

// TestTronBroadcastReturnsOurOwnHash proves the value handed back to
// BroadcastInitial is the intent's hash rather than the node's reply.
//
// Tron's broadcast reply carries a result CODE, not a transaction id. Returning
// that code would fail BroadcastInitial's hash comparison on every single send,
// and the sweep would be recorded ambiguous — signed, possibly sent, and never
// settled — every time.
func TestTronBroadcastReturnsOurOwnHash(t *testing.T) {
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

// TestTronBroadcastTreatsARefusalAsAmbiguous is the most counter-intuitive rule
// in the lane, and the one worth pinning.
//
// Tron answers a duplicate submission with DUP_TRANSACTION_ERROR — a refusal
// that means the transaction was ALREADY accepted. Reporting a refusal as a
// durable rejection would release the fee hold and re-plan the address while the
// first transfer was still confirming, which is a double spend of the plan.
// Returning an error keeps it ambiguous, and the expiration resolves it.
func TestTronBroadcastTreatsARefusalAsAmbiguous(t *testing.T) {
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
	// The node's own classification must survive into the error, because it is
	// the only clue an operator has about why the send did not land.
	if !strings.Contains(err.Error(), "DUP_TRANSACTION_ERROR") {
		t.Fatalf("the refusal lost the node's code: %v", err)
	}

	// A transport error is likewise never a rejection: the bytes may well have
	// reached a node.
	broadcaster.accepted, broadcaster.err = false, errors.New("connection reset")
	if _, err := worker.broadcastTronSweep(
		t.Context(), []byte{0x01}, "0x"+strings.Repeat("cd", 32),
	); err == nil {
		t.Fatal("a transport failure was reported as success")
	}
}

// TestSweepReservationTokensAreDerivedFromTheItemAndFamily proves two workers racing the
// same item converge instead of colliding.
//
// ReservationToken is the idempotency key. A random one per attempt would make
// the two workers issue two DIFFERENT commands for one item, and the loser would
// be refused as a conflict after its node calls were already spent.
func TestSweepReservationTokensAreDerivedFromTheItemAndFamily(t *testing.T) {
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
	// It must also not collide with the plan id derived from the same item, which
	// is a different identity in the same table family.
	if tron.reservationToken(item) == nativePlanID(item, item) {
		t.Fatal("the reservation token collides with a plan id")
	}
	// The salts are load-bearing and pinned literally: a changed salt is a
	// different command for the same item, so every in-flight reservation on
	// that family would stop replaying and be refused as a conflict.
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

// TestTronSweepTaskNamesCoverEveryTask is the guard on ValidateTasks.
// TestTronSweepTaskNamesCoverEveryTask is the guard on ValidateTasks.
//
// ValidateTasks compares the scheduled set against TaskNames. If Tasks
// grew a loop that the name list did not, coverage would still pass and the new
// loop would be reported as unexpected — but if the list grew and Tasks did not,
// startup would fail with a missing task nobody wrote. Either drift is caught
// here rather than at boot.
func TestTronSweepTaskNamesCoverEveryTask(t *testing.T) {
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
	// The expiry loop is the one whose absence is silent: without it a wedged fee
	// hold is never released and a project's available balance stays understated
	// with nothing logging an error.
	if _, ok := named["canonical-tron-sweep-expiry"]; !ok {
		t.Fatal("the expiry task is not in the name list")
	}
}

// TestTronFeePolicyDigestTracksTheFeeModel proves the digest is derived rather
// than declared.
//
// A plan pins the digest of the policy it was quoted under so a reader can tell
// whether two plans are comparable. A hand-set constant would stay put while the
// byte estimates changed underneath it, and plans quoted under materially
// different rules would claim to share a policy.
func TestTronFeePolicyDigestTracksTheFeeModel(t *testing.T) {
	digest := TronFeePolicyDigest()
	if !matchesPOSIX(`^sha256:[0-9a-f]{64}$`, digest) {
		t.Fatalf("the fee policy digest is not in the schema's shape: %q", digest)
	}
	if digest != TronFeePolicyDigest() {
		t.Fatal("the fee policy digest is not stable across calls")
	}
	// And it must actually depend on the constants it claims to describe.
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
