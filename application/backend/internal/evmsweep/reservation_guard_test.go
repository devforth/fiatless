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

// Fires each fence in reserveLatestNativePlan through XRPL; the body is shared with Tron and Solana.

const (
	// Long enough to reach the first freshness check on a loaded host, short enough to go stale in a test.
	xrplGuardQuoteMaxAge = 3 * time.Second
	// Outlasts the test, so a quote expires on the quote rule, not the observation rule.
	xrplGuardObservationMaxAge = 90 * time.Second
	xrplGuardWaitTimeout       = 30 * time.Second
)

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

// Carries the goroutine's failures back: t.Fatal must not run off the test goroutine.
type reservationOutcome struct {
	reservation EVMSweepFeeReservation
	replayed    bool
	err         error
}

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

// holdAddressLane holds the lane lock in an open transaction until release; an xact advisory lock cannot leak.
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

// Racing inserts serialise and all succeed, so only a backend parked in the lock manager proves the mutex.
// A reservation that finishes first never blocked, and is reported as such rather than as a timeout.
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

// The quote age is read from the database: the guard uses clock_timestamp(), and a Go clock would skew.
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

// xrplGuardFixture stops at a written plan, where every reservation below starts.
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

// assertNoHold: no fee held and the item still queued for the next tick.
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

// Must block inside acquire_evm_address_lane_lock: the insert trigger takes the same advisory lock later.
func TestTheAddressLaneMutexBlocksAConcurrentSweepReservation(t *testing.T) {
	fixture, observationID, _ := xrplGuardFixture(t, xrplSweepPolicies(t))

	release := holdAddressLane(
		t, fixture.db, fixture.blockchainID, fixture.deposit.address,
	)
	done := reserveInBackground(fixture, observationID)

	waitEvent, query := waitForBlockedBackend(
		t, fixture.db, done, "the contending sweep reservation",
	)
	if waitEvent != "advisory" {
		t.Fatalf("the contender waited on %q, not the advisory lane lock; query: %s",
			waitEvent, strings.TrimSpace(query))
	}
	if !strings.Contains(query, "acquire_evm_address_lane_lock") {
		t.Fatalf("the contender blocked inside %q, not inside the address lane lock",
			strings.TrimSpace(query))
	}
	// Blocked before writing: a waiting address must not consume solvency headroom.
	if got := fixture.scalar(t, `
		SELECT count(*) FROM evm_sweep_fee_reservations WHERE blockchain_id = ?
	`, fixture.blockchainID); got != 0 {
		t.Fatalf("the blocked reservation had already written %d fee holds", got)
	}

	// A queue, not a refusal: once released, the same reservation completes.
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

// The quote goes stale on the lane mutex; a canary trigger ensures the first freshness check refuses it.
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

// A trigger delays the insert past the quote window; its sequence survives rollback, proving the write ran.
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
	assertNoHold(t, fixture)
}

// The schema only refuses a retain below the reserve; only validXRPLNativePlan catches one above it.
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
				SessionID:    uuid.New(),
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
	priced := flatFeePlan(claim.nativePlanClaim, claim.RetainWithReserve, feeDrops, true)
	priced.Quote.StartedAt, priced.Quote.BlockPosition = time.Now().UTC(), 1
	base := buildXRPLNativePlan(claim, network, priced)
	base.PlanGeneration = 1
	if base.AmountAtomic.Coefficient().Cmp(big.NewInt(expectedDrops)) != 0 {
		t.Fatalf("the builder produced amount %s, want %d drops -- the fixture is "+
			"wrong before any refusal is asserted",
			base.AmountAtomic.Coefficient(), expectedDrops)
	}

	// Conservation plus the amount recomputation imply the retain equality, so no case isolates that clause.
	for _, test := range []struct {
		name  string
		plan  models.EVMSweepNativePlan
		claim xrplPlanClaim
	}{
		{
			// Every CHECK and the reserve trigger accept this plan.
			name:  "one drop more retained than the rule allows",
			claim: claim,
			plan:  withDrops(base, retainDrops+1, expectedDrops-1),
		},
		{
			name:  "one drop less retained than the rule allows",
			claim: claim,
			plan:  withDrops(base, retainDrops-1, expectedDrops+1),
		},
		{
			// Only the reserve floor is violated: sweeping this would leave the account below its reserve.
			name: "a reserve that grew past the plan's retain",
			claim: func() xrplPlanClaim {
				grown := claim
				grown.ReserveDrops = retainDrops + 1
				return grown
			}(),
			plan: base,
		},
		{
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
	t.Run("the builder's own plan", func(t *testing.T) {
		if !validXRPLNativePlan(base, claim, network) {
			t.Fatal("the validator refused the plan buildXRPLNativePlan produced")
		}
	})
}

// withDrops moves retain and amount together; conservation ties both to the ceiling.
func withDrops(plan models.EVMSweepNativePlan, retain, amount int64) models.EVMSweepNativePlan {
	plan.RetainAmountAtomic = exactAtomic(big.NewInt(retain))
	plan.AmountAtomic = exactAtomic(big.NewInt(amount))
	return plan
}

// The validate hook and validPreparationLease call sites are untested: the schema makes them unreachable.
