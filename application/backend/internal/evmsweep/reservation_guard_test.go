package evmsweep

import (
	"context"
	"errors"
	"fiatless/internal/testutil"
	"fmt"
	"math/big"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

// This file covers the fences inside reserveLatestNativePlan's money-moving
// transaction: the address-lane mutex and the two freshness revalidations.
//
// A mutation audit of this package found every one of them defeatable with the
// suite still green. The reason is structural rather than accidental: the
// happy-path integration tests reach these lines but never take their refusal
// branch, and a refusal branch that no test reaches is not covered by the test
// that runs past it. Each test below therefore drives the REAL entrypoint into
// the state that makes one fence fire, and asserts which error came back.
//
// All three exercise the shared body through XRPL. reserveLatestNativePlan is
// one function for Tron, Solana and XRPL, so one mutation of a line here
// changes all three chains at once -- which is exactly why the audit's zero
// failures meant zero coverage on all three.

const (
	// The shortest quote window the policy set admits is one second
	// (MinimumProviderQuoteMaxAge). Three gives the reservation room to reach
	// the first freshness check on a loaded host while still going stale inside
	// a test that waits rather than sleeps for minutes.
	xrplGuardQuoteMaxAge = 3 * time.Second
	// Comfortably above the whole test, so a quote that expires here expires on
	// the quote rule and not on the observation rule -- two different branches
	// of revalidateNativeReservationFreshness, and a test that could not tell
	// them apart would not know which one it proved.
	xrplGuardObservationMaxAge = 90 * time.Second
	// How long a poll waits before declaring that the thing it was watching for
	// never happened.
	xrplGuardWaitTimeout = 30 * time.Second
)

// xrplGuardPolicies is xrplSweepPolicies with the freshness windows named
// explicitly.
func xrplGuardPolicies(t *testing.T) PolicySet {
	t.Helper()
	set, err := NewPolicySet([]AssetPolicy{{
		Namespace: XRPLProfile.Namespace, Reference: xrplSweepFixtureReference,
		AssetKey:             "native",
		MinimumSweepAmount:   "0.000001",
		RetainAmount:         "0.5",
		ReferenceMaxBlockGap: 30,
		ObservationMaxAge:    xrplGuardObservationMaxAge,
		ProviderQuoteMaxAge:  xrplGuardQuoteMaxAge,
	}})
	if err != nil {
		t.Fatalf("build the XRPL guard policy set: %v", err)
	}
	return set
}

// reservationOutcome is what the contending goroutine hands back. A test must
// never call t.Fatal off the test's own goroutine, so every failure is carried
// here and asserted by the test.
type reservationOutcome struct {
	reservation EVMSweepFeeReservation
	replayed    bool
	err         error
}

// reserveInBackground starts one real XRPL reservation and returns the channel
// its outcome will arrive on.
func reserveInBackground(
	fixture *xrplSweepFixture, observationID uuid.UUID,
) <-chan reservationOutcome {
	done := make(chan reservationOutcome, 1)
	go func() {
		reservation, replayed, err := fixture.store.ReserveLatestXRPLNativePlan(
			context.Background(), ReservePlanRequest{
				ItemID:           fixture.itemID,
				ObservationID:    observationID,
				ReservationToken: sweepReservationToken(fixture.itemID, "xrpl-sweep-reservation:1"),
				ReservedBy:       xrplSweepFixtureOwner,
			}, fixture.planning,
		)
		done <- reservationOutcome{reservation: reservation, replayed: replayed, err: err}
	}()
	return done
}

// holdAddressLane takes the deposit address's lane in a transaction that is
// left open, and returns the release.
//
// acquire_evm_address_lane_lock is pg_advisory_xact_lock, so the lock lives
// exactly as long as this transaction and cannot leak into another test's
// database -- each test gets its own.
func holdAddressLane(
	t *testing.T, db *gorm.DB, blockchainID uuid.UUID, address string,
) func() {
	t.Helper()
	holder := db.Session(&gorm.Session{NewDB: true}).Begin()
	if holder.Error != nil {
		t.Fatalf("open the lane-holding transaction: %v", holder.Error)
	}
	released := false
	release := func() {
		if released {
			return
		}
		released = true
		_ = holder.Rollback()
	}
	t.Cleanup(release)
	if err := holder.Exec(
		`SELECT acquire_evm_address_lane_lock(?, ?)`, blockchainID, address,
	).Error; err != nil {
		t.Fatalf("take the address lane for %s: %v", address, err)
	}
	return release
}

// waitForBlockedBackend polls pg_stat_activity until a backend other than this
// one is WAITING on a lock in this test's own database, and returns the
// statement it is waiting in.
//
// This is the whole point of the mutex test. N goroutines racing to insert
// produce no loser -- they serialise and all succeed -- so a test that spawned
// contenders and asserted that one failed would pass whether or not the mutex
// existed. Observing the contender parked in the lock manager cannot be
// satisfied by a lock that was never taken.
//
// done is watched alongside the poll: a reservation that finished is a
// reservation that never blocked, which is the mutation's signature and is
// reported as such rather than as a timeout.
func waitForBlockedBackend(
	t *testing.T, db *gorm.DB, done <-chan reservationOutcome, what string,
) (waitEvent string, query string) {
	t.Helper()
	deadline := time.Now().Add(xrplGuardWaitTimeout)
	for {
		select {
		case outcome := <-done:
			t.Fatalf("%s finished without ever blocking (err=%v, reservation=%s); "+
				"nothing was holding it, so the lock it should have waited for "+
				"was never taken", what, outcome.err, outcome.reservation.ID)
		default:
		}
		var row struct {
			WaitEvent string `gorm:"column:wait_event"`
			Query     string `gorm:"column:query"`
		}
		result := db.Raw(`
			SELECT wait_event, query
			  FROM pg_stat_activity
			 WHERE datname = current_database()
			   AND pid <> pg_backend_pid()
			   AND state = 'active'
			   AND wait_event_type = 'Lock'
			 ORDER BY query_start
			 LIMIT 1
		`).Scan(&row)
		if result.Error != nil {
			t.Fatalf("read pg_stat_activity: %v", result.Error)
		}
		if result.RowsAffected == 1 {
			return row.WaitEvent, row.Query
		}
		if time.Now().After(deadline) {
			t.Fatalf("%s never appeared in pg_stat_activity as blocked on a lock "+
				"within %s", what, xrplGuardWaitTimeout)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// awaitReservation collects the background reservation's outcome.
func awaitReservation(t *testing.T, done <-chan reservationOutcome) reservationOutcome {
	t.Helper()
	select {
	case outcome := <-done:
		return outcome
	case <-time.After(xrplGuardWaitTimeout):
		t.Fatal("the reservation never returned after its blocker was released")
		return reservationOutcome{}
	}
}

// waitForExpiredQuote blocks until the DATABASE says the plan's fee quote has
// aged past the policy window.
//
// The age is read from the database on both sides. The guard compares against
// clock_timestamp(), so a test that stamped the deadline in Go would be
// comparing two unsynchronised clocks and would flake on skew rather than on
// the property.
func waitForExpiredQuote(t *testing.T, db *gorm.DB, planID uuid.UUID, window time.Duration) {
	t.Helper()
	deadline := time.Now().Add(xrplGuardWaitTimeout)
	for {
		var expired bool
		result := db.Raw(`
			SELECT clock_timestamp() > fee_quote_started_at + make_interval(secs => ?)
			  FROM evm_sweep_native_plans
			 WHERE id = ?
		`, window.Seconds()+0.5, planID).Scan(&expired)
		if result.Error != nil {
			t.Fatalf("read the plan's quote age: %v", result.Error)
		}
		if result.RowsAffected != 1 {
			t.Fatalf("no plan row %s to age", planID)
		}
		if expired {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("the fee quote on plan %s never aged past %s", planID, window)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// xrplGuardFixture provisions the XRPL lane, enrols the deposit account,
// observes it and writes its plan, which is the state every test below starts
// a reservation from.
func xrplGuardFixture(t *testing.T, policies PolicySet) (*xrplSweepFixture, uuid.UUID, uuid.UUID) {
	t.Helper()
	fixture := newXRPLSweepFixtureWithPolicies(t, policies)
	fixture.enrol(t)
	ctx := context.Background()
	observed, err := fixture.store.ObserveXRPLNativeBalance(
		ctx, fixture.itemID, fixture.observation,
	)
	if err != nil {
		t.Fatalf("observe the XRPL deposit account: %v", err)
	}
	plan, _, err := fixture.store.PlanXRPLNativeLeg(
		ctx, fixture.itemID, observed.Observation.ID, fixture.planning,
	)
	if err != nil {
		t.Fatalf("plan the XRP consolidation: %v", err)
	}
	return fixture, observed.Observation.ID, plan.ID
}

// assertNoHold states the money consequence of a refusal: no fee was held and
// the item is still queued, so the next tick can try again.
func assertNoHold(t *testing.T, fixture *xrplSweepFixture) {
	t.Helper()
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("the refused reservation still wrote %d fee holds", got)
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_items WHERE id = ? AND status = 'queued'
	`, fixture.itemID); got != 1 {
		t.Fatal("the refused reservation moved the item out of queued")
	}
}

// TestTheAddressLaneMutexBlocksAConcurrentSweepReservation covers
// reservation.go's lockAndRequireFreeEVMLanes call -- the double-spend fence
// that stops two sweeps, or a sweep and a withdrawal, spending one address at
// once.
//
// TestTheSolanaAddressLaneIsAMutex already proves the DATABASE function
// excludes. This proves the RESERVATION takes it: those are different claims,
// and the second one is what a mutation audit found no test making. Passing the
// call an empty address list compiles, takes no lock, returns no error, and
// leaves the whole suite green.
//
// The observation is of the contender parked in the lock manager, not of an
// error it returned. A reservation that is refused for any of a dozen reasons
// also "fails"; only a reservation that WAITS proves a mutex is in the path.
//
// WHERE it waits has to be asserted, not just that it waited.
// validate_new_evm_sweep_fee_reservation takes the same lane lock again inside
// the insert, so a reservation with the Go-side call defeated still ends up
// waiting on the same advisory lock -- one statement later, after the account
// is locked and the row is being written. Measured: with the address list
// emptied, this test sees a backend blocked on wait_event 'advisory' inside the
// INSERT. Asserting only "something waited on a lock" would have passed.
func TestTheAddressLaneMutexBlocksAConcurrentSweepReservation(t *testing.T) {
	fixture, observationID, _ := xrplGuardFixture(t, xrplSweepPolicies(t))

	release := holdAddressLane(
		t, fixture.db, fixture.blockchainID, fixture.deposit.address,
	)
	done := reserveInBackground(fixture, observationID)

	waitEvent, query := waitForBlockedBackend(
		t, fixture.db, done, "the contending sweep reservation",
	)
	// WHICH lock, not merely that something waited. A reservation blocked on a
	// row lock somewhere else in the same transaction would satisfy a laxer
	// assertion while the lane mutex went untaken.
	if waitEvent != "advisory" {
		t.Fatalf("the contender waited on %q, not the advisory lane lock; query: %s",
			waitEvent, strings.TrimSpace(query))
	}
	if !strings.Contains(query, "acquire_evm_address_lane_lock") {
		t.Fatalf("the contender blocked inside %q, not inside the address lane lock",
			strings.TrimSpace(query))
	}
	// It blocked BEFORE writing anything. The mutex is placed ahead of the
	// account lock and the insert precisely so a contended address never
	// consumes solvency headroom while it waits.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("the blocked reservation had already written %d fee holds", got)
	}

	// And the lane is a queue, not a refusal: once the holder lets go, the same
	// reservation completes. Without this the guard could be "always refuse".
	release()
	outcome := awaitReservation(t, done)
	if outcome.err != nil {
		t.Fatalf("the reservation failed after the lane was released: %v", outcome.err)
	}
	if outcome.reservation.ID == uuid.Nil {
		t.Fatal("the reservation produced no row after the lane was released")
	}
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations
		 WHERE blockchain_id = ? AND status = 'active'
	`, fixture.blockchainID); got != 1 {
		t.Fatalf("the lane holds %d active fee reservations, want 1", got)
	}
}

// TestASweepPlanThatGoesStaleUnderTheAddressLaneTakesNoHold covers the FIRST
// revalidateNativeReservationFreshness call, the one between the locks and the
// write.
//
// The fee quote is taken before any of these locks exist, so a reservation can
// sit in the lane mutex for as long as whoever holds it takes. This test makes
// that wait outlast the policy's quote window: fresh when the transaction
// checked it on the way in, stale by the time the locks were granted.
//
// The canary is what pins the failure to THIS call rather than to the second
// revalidation a few lines later, which would catch the same staleness after
// the hold had been written and rolled back. A trigger that refuses any insert
// into evm_sweep_fee_reservations turns "wrote it and rolled back" into a
// different, loud error -- so defeating this guard changes the answer.
func TestASweepPlanThatGoesStaleUnderTheAddressLaneTakesNoHold(t *testing.T) {
	fixture, observationID, planID := xrplGuardFixture(t, xrplGuardPolicies(t))
	testutil.MustExec(t, fixture.db, `
		CREATE FUNCTION test_refuse_stale_fee_hold() RETURNS trigger
		LANGUAGE plpgsql AS $$
		BEGIN
			RAISE EXCEPTION 'a fee hold was written for a stale sweep plan';
		END $$`)
	testutil.MustExec(t, fixture.db, `
		CREATE TRIGGER zz_test_stale_plan_canary
		BEFORE INSERT ON evm_sweep_fee_reservations
		FOR EACH ROW EXECUTE FUNCTION test_refuse_stale_fee_hold()`)

	release := holdAddressLane(
		t, fixture.db, fixture.blockchainID, fixture.deposit.address,
	)
	done := reserveInBackground(fixture, observationID)
	if _, query := waitForBlockedBackend(
		t, fixture.db, done, "the sweep reservation",
	); !strings.Contains(query, "acquire_evm_address_lane_lock") {
		t.Fatalf("the reservation blocked inside %q, not the address lane lock",
			strings.TrimSpace(query))
	}
	waitForExpiredQuote(t, fixture.db, planID, xrplGuardQuoteMaxAge)
	release()

	outcome := awaitReservation(t, done)
	if !errors.Is(outcome.err, ErrReservationStale) ||
		!errors.Is(outcome.err, ErrPlanningEvidenceExpired) {
		t.Fatalf("got %v, want a stale-evidence refusal; the canary's message "+
			"means the hold was written first and this guard did not fire", outcome.err)
	}
	if outcome.reservation.ID != uuid.Nil || outcome.replayed {
		t.Fatalf("a stale plan produced reservation %s (replayed=%t)",
			outcome.reservation.ID, outcome.replayed)
	}
	assertNoHold(t, fixture)
}

// TestASweepPlanThatGoesStaleBeforeCommitTakesNoHold covers the SECOND
// revalidateNativeReservationFreshness call -- the one after the row is
// written, which the code's own comment calls the only moment the quote's age
// is authoritative.
//
// Nothing between the two calls can be blocked from another session, so the
// window is opened where the write itself is: a trigger that delays the insert
// past the quote window. That is not an exotic state -- a slow disk, a lock
// wait or a saturated pool does the same thing, and the guard exists because
// the transaction can take arbitrarily long to reach its commit.
//
// Defeating this one COMMITS the reservation: the hold exists, the item is
// reserved, and the sweep goes on to sign against a quote the policy already
// considers expired. Nothing else in the transaction notices.
//
// # The insert has to be PROVEN to have happened
//
// Without that proof this test can pass for the wrong guard. Its window is
// short (ProviderQuoteMaxAge is 3s), and on a loaded host -- -p 4, fourteen
// containers -- more than that can elapse between the plan's write and the
// FIRST revalidation. Then :548 refuses instead: same ErrReservationStale, same
// ErrPlanningEvidenceExpired, same empty tables, and a green test that proved
// the other guard. A later mutation run would read :571 as uncovered and nobody
// would know why.
//
// A sequence is the pin. nextval survives the rollback that undoes the insert,
// so `is_called` is durable evidence that the transaction really reached the
// write -- which it can only do by passing :548 with a fresh quote. The trigger
// also refuses outright if the insert begins after the window has already
// closed, which under unmutated code means :548 let a stale plan through.
func TestASweepPlanThatGoesStaleBeforeCommitTakesNoHold(t *testing.T) {
	fixture, observationID, _ := xrplGuardFixture(t, xrplGuardPolicies(t))
	testutil.MustExec(t, fixture.db, `CREATE SEQUENCE test_fee_hold_inserts`)
	testutil.MustExec(t, fixture.db, fmt.Sprintf(`
		CREATE FUNCTION test_delay_fee_hold() RETURNS trigger
		LANGUAGE plpgsql AS $$
		DECLARE quoted_at TIMESTAMPTZ;
		BEGIN
			PERFORM nextval('test_fee_hold_inserts');
			SELECT fee_quote_started_at INTO quoted_at
			  FROM evm_sweep_native_plans WHERE id = NEW.native_plan_id;
			IF clock_timestamp() > quoted_at + make_interval(secs => %0.1f) THEN
				RAISE EXCEPTION 'the fee hold insert began after the quote window closed';
			END IF;
			PERFORM pg_sleep(%0.1f);
			RETURN NEW;
		END $$`, xrplGuardQuoteMaxAge.Seconds(), xrplGuardQuoteMaxAge.Seconds()+2))
	testutil.MustExec(t, fixture.db, `
		CREATE TRIGGER zz_test_slow_fee_hold
		BEFORE INSERT ON evm_sweep_fee_reservations
		FOR EACH ROW EXECUTE FUNCTION test_delay_fee_hold()`)

	outcome := awaitReservation(t, reserveInBackground(fixture, observationID))
	// This first: an assertion about WHICH guard refused is worthless until the
	// transaction is known to have got as far as the write.
	if fixture.scalar(t, `SELECT is_called::int FROM test_fee_hold_inserts`) != 1 {
		t.Fatalf("the reservation never reached the fee-hold insert (err=%v), so it "+
			"was refused before the pre-commit revalidation -- most likely by the "+
			"first one, on a host slow enough that %s elapsed before it ran",
			outcome.err, xrplGuardQuoteMaxAge)
	}
	if !errors.Is(outcome.err, ErrReservationStale) ||
		!errors.Is(outcome.err, ErrPlanningEvidenceExpired) {
		t.Fatalf("got %v, want a stale-evidence refusal: the quote expired while "+
			"the hold was being written, which is the only thing the pre-commit "+
			"revalidation exists to catch", outcome.err)
	}
	if outcome.reservation.ID != uuid.Nil || outcome.replayed {
		t.Fatalf("a stale plan produced reservation %s (replayed=%t)",
			outcome.reservation.ID, outcome.replayed)
	}
	// The write really did happen and really was undone.
	assertNoHold(t, fixture)
}

// TestValidXRPLNativePlanRefusesARetainTheSchemaWouldAccept covers the rule the
// per-chain validate hook carries, as a pure function.
//
// The CALL SITE at reservation.go:504 is unreachable (see the closing comment
// below) -- but that only relocates the exposure, it does not close it.
// enforce_xrpl_sweep_native_plan_reserve raises on
// `NEW.retain_amount_atomic < required_drops` and on nothing else: a retain
// ABOVE the reserve satisfies every constraint in the schema, and a plan
// retaining more than it should sweeps less than it should, silently and
// forever. validXRPLNativePlan is where that rule lives, it is the ONLY place
// it lives, and it had no test at any of its three call sites.
//
// It matters most on the create-in-this-call path: buildXRPLNativePlan hands
// its plan to persistNativePlan without validating it, so for a plan written
// during a reservation's own buildPlan, this function is the first and only
// thing that ever checks the row.
//
// The base plan comes from the real builder rather than a literal, so the case
// that must PASS is the one production actually produces; every refusal case
// below moves exactly one number off it.
func TestValidXRPLNativePlanRefusesARetainTheSchemaWouldAccept(t *testing.T) {
	const (
		ceilingDrops  = int64(100_000_000)
		minimumDrops  = int64(1)
		reserveDrops  = int64(1_400_000)
		policyRetain  = int64(500_000)
		retainDrops   = reserveDrops + policyRetain
		feeDrops      = int64(20)
		expectedDrops = ceilingDrops - retainDrops - feeDrops
	)
	deposit, treasury := newXRPLSweepKey(t), newXRPLSweepKey(t)
	blockchainID := uuid.New()
	blockHash := "0x" + strings.Repeat("ab", 32)
	network, err := NewXRPLPlanningNetwork(
		blockchainID, xrplSweepFixtureReference, xrplSweepFixtureProvider,
		&stubXRPLNode{reference: xrplSweepFixtureReference}, feeDrops,
	)
	if err != nil {
		t.Fatalf("build the XRPL planning network: %v", err)
	}
	claim := xrplPlanClaim{
		nativePlanClaim: nativePlanClaim{
			Session: planningSessionRow{
				SessionID: uuid.New(), ProjectID: uuid.New(),
				BlockchainID: blockchainID, ChainAssetID: uuid.New(),
				SweepPolicyDigest: "sha256:" + strings.Repeat("cd", 32),
				TreasuryAddress:   treasury.address,
			},
			Item: nativePlanItem{
				ItemID: uuid.New(), SourceAddress: deposit.address, ChainID: 0,
			},
			Observation: models.EVMSweepBalanceObservation{
				ID: uuid.New(), BlockHash: blockHash,
			},
			MinimumAtomic: big.NewInt(minimumDrops),
			RetainAtomic:  big.NewInt(policyRetain),
			CeilingAtomic: big.NewInt(ceilingDrops),
		},
		ReserveDrops:      reserveDrops,
		RetainWithReserve: big.NewInt(retainDrops),
	}
	base := buildXRPLNativePlan(claim, network, &referenceNativeFeeEvidence{
		maximumFeeAtomic: feeDrops, quoteStartedAt: time.Now().UTC(),
		blockHash: blockHash, blockPosition: 1,
	})
	base.PlanGeneration = 1
	if base.AmountAtomic.Coefficient().Cmp(big.NewInt(expectedDrops)) != 0 {
		t.Fatalf("the builder produced amount %s, want %d drops -- the fixture is "+
			"wrong before any refusal is asserted",
			base.AmountAtomic.Coefficient(), expectedDrops)
	}

	// Conservation (retain + fee + amount = ceiling) is checked at the end of
	// the validator, and the amount is recomputed from the claim's own retain.
	// Between them they IMPLY the exact-equality clause: a plan whose retain
	// differs from claim.RetainWithReserve cannot satisfy both. So no case here
	// isolates that clause, and none pretends to -- what is asserted is the
	// PROPERTY, that such a plan is refused.
	for _, test := range []struct {
		name  string
		plan  models.EVMSweepNativePlan
		claim xrplPlanClaim
	}{
		{
			// THE ONE THE SCHEMA WOULD TAKE. One drop more retained than the
			// reserve rule allows, with the amount lowered to keep the account's
			// arithmetic consistent, so this is a plan every CHECK and the
			// migration-103 trigger accept.
			name:  "one drop more retained than the rule allows",
			claim: claim,
			plan:  withDrops(base, retainDrops+1, expectedDrops-1),
		},
		{
			// The direction the trigger does catch, stated in Go's own terms so
			// the two never disagree about it.
			name:  "one drop less retained than the rule allows",
			claim: claim,
			plan:  withDrops(base, retainDrops-1, expectedDrops+1),
		},
		{
			// The reserve-floor restatement, isolated: the account acquired
			// objects and its reserve rose past what this plan retains. Nothing
			// else moves -- RetainWithReserve still equals the plan's retain, so
			// the equality clause, the recomputation and conservation all still
			// hold, and only the floor is violated. Sweeping this plan would
			// leave the account below its reserve.
			name: "a reserve that grew past the plan's retain",
			claim: func() xrplPlanClaim {
				grown := claim
				grown.ReserveDrops = retainDrops + 1
				return grown
			}(),
			plan: base,
		},
		{
			// The amount recomputation: one drop more swept than the claim's own
			// numbers allow.
			name:  "one drop more swept than the claim allows",
			claim: claim,
			plan:  withDrops(base, retainDrops, expectedDrops+1),
		},
	} {
		t.Run(test.name, func(t *testing.T) {
			if validXRPLNativePlan(test.plan, test.claim, network) {
				t.Fatalf("accepted a plan retaining %s of a %d drop ceiling against "+
					"a %d drop reserve, sweeping %s",
					test.plan.RetainAmountAtomic.Coefficient(), ceilingDrops,
					test.claim.ReserveDrops, test.plan.AmountAtomic.Coefficient())
			}
		})
	}
	// And the plan the builder actually produces is accepted, or every refusal
	// above would be satisfied by a validator that refuses everything.
	t.Run("the builder's own plan", func(t *testing.T) {
		if !validXRPLNativePlan(base, claim, network) {
			t.Fatal("the validator refused the plan buildXRPLNativePlan produced")
		}
	})
}

// withDrops restates one plan's retain and amount. Both move together because
// the validator's conservation identity ties them to the ceiling.
func withDrops(plan models.EVMSweepNativePlan, retain, amount int64) models.EVMSweepNativePlan {
	plan.RetainAmountAtomic = exactAtomic(big.NewInt(retain))
	plan.AmountAtomic = exactAtomic(big.NewInt(amount))
	return plan
}

// The two remaining CALL SITES named by the audit are not covered here, and the
// reason is a finding rather than an omission: no state a test can build reaches
// either branch. That is a statement about the call sites only. The rule behind
// one of them is NOT held by the database and is tested directly above
// (TestValidXRPLNativePlanRefusesARetainTheSchemaWouldAccept); the rule behind
// the other is, and its function is tested in execution_types_test.go.
//
// reservation.go's per-chain `validate` hook compares the persisted plan
// against a claim rebuilt under lock. Every input to that comparison is frozen
// before the reservation starts: evm_sweep_native_plans, evm_sweep_balance_
// observations and xrpl_sweep_account_reserves each carry a BEFORE UPDATE OR
// DELETE trigger that refuses mutation outright; evm_sweep_items.source_address
// and derivation_path are frozen by protect_evm_sweep_item_pre_sign_lifecycle;
// the policy is compared by digest against the session inside prepareNativePlan
// and the session's treasury against chain_signer_bindings.main_address inside
// lockPlanningAuthority; and PlanXRPLNativeLeg applies the SAME validator to
// the same evidence on its replay path microseconds earlier, from outside the
// transaction. A divergence therefore surfaces as ErrPolicyDrift or
// ErrNativePlanConflict from the planner, never from the hook.
//
// tron_worker.go's `!validPreparationLease(*lease)` is the same shape. Every
// clause maps onto a CHECK on evm_sweep_leg_executions (plan_generation > 0,
// max_attempts > 0, attempt_count <= max_attempts, the kind and address shape
// sets, and ck_evm_sweep_leg_executions_lease, which requires a positive
// fencing token, a positive attempt count and lease_expires_at > lease_
// acquired_at on exactly the 'signing' rows a claim produces), onto
// samePreparationExecution -- which re-checks the ordinal, kind, addresses,
// ids and generation inside ClaimPreparation -- or onto a Go argument
// ClaimPreparation validated on entry. The function itself is covered by
// TestValidPreparationLeaseNativeAndOneLegShapes; the call site cannot be
// reached without a row Postgres will not store.
