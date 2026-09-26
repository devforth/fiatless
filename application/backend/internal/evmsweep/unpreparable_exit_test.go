package evmsweep

import (
	"context"
	"errors"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/tasks"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/gorm"
)

type unpreparableLane interface {
	core() *consolidationCore
	sweepToReservation(t *testing.T)
	laneTasks() []tasks.Task
}

// A leg whose preparation ran out of attempts holds its fee and its address lane until the lane itself ends it.
func TestEveryLaneEndsALegWhosePreparationRanOutOfAttempts(t *testing.T) {
	for _, lane := range []struct {
		name string
		open func(t *testing.T) unpreparableLane
	}{
		{"tron", func(t *testing.T) unpreparableLane { return newTronSweepFixture(t) }},
		{"solana", func(t *testing.T) unpreparableLane {
			return newSolanaSweepFixture(t, models.AssetStandardNative, true)
		}},
		{"xrpl", func(t *testing.T) unpreparableLane { return newXRPLSweepFixture(t) }},
	} {
		t.Run(lane.name, func(t *testing.T) {
			f := lane.open(t)
			c := f.core()
			f.sweepToReservation(t)
			executionID := exhaustPreparation(t, c)
			requireLeg(t, c, "signing", "active")

			testutil.WithPostgresRole(t, c.db, testutil.PostgresRuntimeRole, func(runtime *gorm.DB) {
				schemaOwner := c.executions.db
				c.executions.db = runtime
				defer func() { c.executions.db = schemaOwner }()
				runEveryLaneTask(t, f.laneTasks())
			})
			requireLeg(t, c, "operator_attention", "released")
			if got := c.scalar(t, `
				SELECT count(*)
				  FROM evm_sweep_leg_executions AS execution
				  JOIN evm_sweep_items AS item ON item.id = execution.evm_sweep_item_id
				  JOIN evm_sweep_fee_reservations AS reservation
				    ON reservation.id = execution.fee_reservation_id
				 WHERE execution.id = ?
				   AND execution.attention_reason_code = 'preparation_attempts_exhausted'
				   AND item.status = 'skipped'
				   AND item.skip_reason_code = 'preparation_attempts_exhausted'
				   AND reservation.release_reason_code = 'preparation_attempts_exhausted'`,
				executionID); got != 1 {
				t.Fatal("the leg did not end on its own proof, with its own reason codes")
			}
			if got := c.scalar(t, `
				SELECT count(*) FROM active_evm_address_lanes
				 WHERE blockchain_id = ? AND address = ?`,
				c.blockchainID, c.seed.depositAddress); got != 0 {
				t.Fatalf("the address is still named by %d active lanes, so no asset is swept from it again", got)
			}
			// Nothing is left to end: an idle tick is not an error.
			runLaneTask(t, f.laneTasks(), "unpreparable")
		})
	}
}

// Every loop the lane schedules, once; which one ends the leg is the lane's business.
func runEveryLaneTask(t *testing.T, scheduled []tasks.Task) {
	t.Helper()
	for _, task := range scheduled {
		if err := task.Do(context.Background()); err != nil {
			t.Fatalf("task %s: %v", task.Name, err)
		}
	}
}

// Each claim's lease lapses unused, as a worker that dies mid-preparation leaves it.
func exhaustPreparation(t *testing.T, c *consolidationCore) uuid.UUID {
	t.Helper()
	const lease = 100 * time.Millisecond
	networks := []uuid.UUID{c.blockchainID}
	var executionID uuid.UUID
	for claims := 0; ; claims++ {
		claimed, err := c.executions.ClaimPreparation(context.Background(), "dying-preparer", lease, networks)
		if errors.Is(err, ErrNoPreparation) {
			break
		}
		if err != nil {
			t.Fatalf("claim %d: %v", claims+1, err)
		}
		if claims >= defaultExecutionMaxAttempts {
			t.Fatalf("claimed %d times, past the attempt ceiling", claims+1)
		}
		executionID = claimed.ExecutionID
		time.Sleep(lease + 50*time.Millisecond)
	}
	if got := c.scalar(t, `
		SELECT count(*) FROM evm_sweep_leg_executions
		 WHERE id = ? AND status = 'signing' AND attempt_count >= max_attempts
		   AND lease_expires_at <= clock_timestamp()`, executionID); got != 1 {
		t.Fatal("fixture: the leg is not signing at its attempt ceiling with a lapsed lease")
	}
	return executionID
}

func (f *xrplSweepFixture) sweepToReservation(t *testing.T) {
	t.Helper()
	f.enrol(t)
	if err := f.worker.ReserveNext(context.Background()); err != nil {
		t.Fatalf("reserve the XRP consolidation: %v", err)
	}
}
