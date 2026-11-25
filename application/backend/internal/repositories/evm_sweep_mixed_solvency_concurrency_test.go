package repositories_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

func TestEVMSweepMixedWithdrawalAndSweepReservationsSerializeSameAccount(t *testing.T) {
	t.Parallel()
	const (
		accountBalance   = "0.000025"
		withdrawalAmount = "0.000005"
		withdrawalOwner  = "mixed-solvency-withdrawal"
	)
	fixture := newSweepReservationNativeFixture(t, accountBalance)
	withdrawal := createOutboundWithdrawal(
		t, fixture.db, fixture.asset, fixture.asset.NativeAssetID, withdrawalAmount,
	)
	withdrawalFence := claimOutboundWithdrawal(
		t, fixture.db, withdrawal.ID, withdrawalOwner,
	)
	withdrawalReservation := newOutboundReservation(
		fixture.account, withdrawal, models.WithdrawalReservationPurposePrincipal,
		withdrawalAmount, withdrawalFence, withdrawalOwner,
	)

	balance := testutil.MustParseExactAmount(accountBalance)
	withdrawalHold := testutil.MustParseExactAmount(withdrawalAmount)
	jointHold, err := withdrawalHold.Add(fixture.reservation.Amount)
	if err != nil {
		t.Fatal(err)
	}
	if withdrawalHold.Cmp(balance) > 0 || fixture.reservation.Amount.Cmp(balance) > 0 ||
		jointHold.Cmp(balance) <= 0 {
		t.Fatalf(
			"invalid mixed-solvency fixture: balance=%s withdrawal=%s sweep=%s joint=%s",
			balance, withdrawalHold, fixture.reservation.Amount, jointHold,
		)
	}

	type admissionResult struct {
		kind string
		err  error
	}
	ready := make(chan string, 2)
	start := make(chan struct{})
	admitted := make(chan string, 2)
	release := make(chan struct{})
	done := make(chan admissionResult, 2)

	run := func(kind string, admit func(*gorm.DB) error) {
		go func() {
			err := fixture.db.Transaction(func(tx *gorm.DB) error {
				if err := tx.Exec("SET LOCAL lock_timeout = '10s'").Error; err != nil {
					return err
				}
				ready <- kind
				<-start
				if err := admit(tx); err != nil {
					return err
				}
				admitted <- kind
				<-release
				return nil
			})
			done <- admissionResult{kind: kind, err: err}
		}()
	}

	run("withdrawal", func(tx *gorm.DB) error {
		return tx.Omit(clause.Associations).Create(&withdrawalReservation).Error
	})
	run("sweep", func(tx *gorm.DB) error {
		if err := updateSweepItemStatus(tx, fixture.item.ID, "reserved"); err != nil {
			return err
		}
		if err := insertSweepFeeReservation(tx, fixture.reservation); err != nil {
			return err
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	})

	for range 2 {
		select {
		case <-ready:
		case <-time.After(5 * time.Second):
			close(start)
			close(release)
			t.Fatal("mixed admission transactions did not reach the start barrier")
		}
	}
	close(start)

	var (
		firstAdmission string
		protocolErr    error
		results        []admissionResult
	)
	select {
	case firstAdmission = <-admitted:
	case result := <-done:
		results = append(results, result)
		protocolErr = fmt.Errorf(
			"%s admission ended before either transaction was admitted: %w",
			result.kind, result.err,
		)
	case <-time.After(5 * time.Second):
		protocolErr = fmt.Errorf("neither mixed admission reached PostgreSQL")
	}

	if firstAdmission != "" {
		deadline := time.Now().Add(5 * time.Second)
		blockedObserved := false
		for protocolErr == nil && !blockedObserved && time.Now().Before(deadline) {
			select {
			case second := <-admitted:
				protocolErr = fmt.Errorf(
					"%s and %s were both admitted before either committed",
					firstAdmission, second,
				)
				continue
			default:
			}

			var blocked bool
			if err := fixture.db.Raw(`
				SELECT EXISTS (
					SELECT 1
					  FROM pg_stat_activity AS activity
					 WHERE activity.datname = current_database()
					   AND activity.pid <> pg_backend_pid()
					   AND cardinality(pg_blocking_pids(activity.pid)) > 0
					   AND (
					       activity.query ILIKE '%withdrawal_reservations%' OR
					       activity.query ILIKE '%evm_sweep_fee_reservations%'
					   )
				)
			`).Scan(&blocked).Error; err != nil {
				protocolErr = fmt.Errorf("inspect mixed admission lock waiter: %w", err)
			} else if blocked {
				blockedObserved = true
			}
			time.Sleep(10 * time.Millisecond)
		}
		if protocolErr == nil && !blockedObserved {
			protocolErr = fmt.Errorf("second mixed admission never waited on PostgreSQL serialization")
		}
	}
	close(release)

	for len(results) < 2 {
		select {
		case result := <-done:
			results = append(results, result)
		case <-time.After(10 * time.Second):
			t.Fatal("mixed admission transactions did not finish after lock release")
		}
	}
	if protocolErr != nil {
		t.Fatal(protocolErr)
	}

	var winner string
	for _, result := range results {
		if result.err == nil {
			if winner != "" {
				t.Fatalf("both mixed admissions committed: %s and %s", winner, result.kind)
			}
			winner = result.kind
			continue
		}
		if postgresCode(result.err) != "23514" ||
			!strings.Contains(result.err.Error(), "insufficient confirmed project asset balance") {
			t.Fatalf("%s admission error = %T %v", result.kind, result.err, result.err)
		}
	}
	if winner == "" || winner != firstAdmission {
		t.Fatalf("mixed admission winner = %q, first admitted = %q", winner, firstAdmission)
	}

	var withdrawalCount, sweepCount int64
	if err := fixture.db.Model(&WithdrawalReservation{}).
		Where("project_asset_account_id = ? AND status = 'active'", fixture.account.ID).
		Count(&withdrawalCount).Error; err != nil {
		t.Fatalf("count active withdrawal holds: %v", err)
	}
	if err := fixture.db.Raw(`
		SELECT count(*)
		  FROM evm_sweep_fee_reservations
		 WHERE project_asset_account_id = ? AND status = 'active'
	`, fixture.account.ID).Scan(&sweepCount).Error; err != nil {
		t.Fatalf("count active sweep holds: %v", err)
	}
	if withdrawalCount+sweepCount != 1 ||
		(winner == "withdrawal" && withdrawalCount != 1) ||
		(winner == "sweep" && sweepCount != 1) {
		t.Fatalf(
			"final active holds withdrawal/sweep=%d/%d for winner %q",
			withdrawalCount, sweepCount, winner,
		)
	}

	var totals struct {
		Posted string `gorm:"column:posted"`
		Held   string `gorm:"column:held"`
	}
	if err := fixture.db.Raw(`
		SELECT (
			SELECT COALESCE(SUM(
				CASE WHEN posting.direction = 'credit'
				     THEN posting.amount ELSE -posting.amount END
			), 0)::text
			  FROM project_asset_postings AS posting
			 WHERE posting.project_asset_account_id = ?
		) AS posted,
		(
			SELECT COALESCE(SUM(hold.amount), 0)::text
			  FROM active_project_asset_holds AS hold
			 WHERE hold.project_asset_account_id = ?
		) AS held
	`, fixture.account.ID, fixture.account.ID).Scan(&totals).Error; err != nil {
		t.Fatalf("load final mixed-solvency totals: %v", err)
	}
	posted := testutil.MustParseExactAmount(totals.Posted)
	held := testutil.MustParseExactAmount(totals.Held)
	if posted.Cmp(balance) != 0 || held.Cmp(posted) > 0 {
		t.Fatalf("final active holds %s exceed posted balance %s", held, posted)
	}
}
