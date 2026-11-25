package repositories_test

import (
	"fmt"
	"sort"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type sweepReservationNativeFixture struct {
	nativePlanFixture
	account     models.ProjectAssetAccount
	plan        models.EVMSweepNativePlan
	reservation evmsweep.EVMSweepFeeReservation
}

type sweepReservationERC20Fixture struct {
	erc20PlanFixture
	account     models.ProjectAssetAccount
	plan        models.EVMSweepERC20Plan
	topUp       models.EVMSweepERC20PlanLeg
	transfer    models.EVMSweepERC20PlanLeg
	reservation evmsweep.EVMSweepFeeReservation
}

type activeHoldRow struct {
	ProjectAssetAccountID uuid.UUID          `gorm:"column:project_asset_account_id"`
	Amount                ledger.ExactAmount `gorm:"column:amount"`
	RawAmount             string             `gorm:"column:raw_amount"`
	HoldKind              string             `gorm:"column:hold_kind"`
	HoldID                uuid.UUID          `gorm:"column:hold_id"`
	OwnerID               uuid.UUID          `gorm:"column:owner_id"`
}

// The signing mutex lives on active_evm_address_lanes via the fee reservation, not on enrolment.
func TestEVMSweepReservationReservedSourceMutex(t *testing.T) {
	t.Parallel()
	fixture := newSweepReservationNativeFixture(t, "1")
	if err := reserveSweepFee(
		fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
	); err != nil {
		t.Fatalf("reserve source mutex owner: %v", err)
	}
	source := strings.ToLower(*fixture.wallet.Address)
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND address = ? AND owner_kind = 'sweep'
	`, fixture.asset.BlockchainID, source); got != 1 {
		t.Fatalf("sweep-owned address lanes while a hold is active = %d, want 1", got)
	}

	session := newQueuedSweepSessionForAsset(
		t, fixture.db, fixture.asset, fixture.asset.TokenAssetID,
	)
	contender := newSweepItem(session, fixture.wallet)
	if err := fixture.db.Omit(clause.Associations).Create(&contender).Error; err != nil {
		t.Fatalf("a second asset was refused an address the first has reserved: %v", err)
	}

	if err := cancelSweepSession(
		fixture.db, fixture.item.SessionID, fixture.item.ID,
		fixture.reservation.ID, "lane-canceller",
	); err != nil {
		t.Fatalf("release reserved source mutex: %v", err)
	}
	if got := sweepScalar(t, fixture.db, `
		SELECT count(*) FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND address = ?
	`, fixture.asset.BlockchainID, source); got != 0 {
		t.Fatalf("address lanes after the hold released = %d, want 0", got)
	}
}

func TestEVMSweepReservationDeferredLifecycle(t *testing.T) {
	t.Parallel()
	t.Run("reserved item requires active hold", func(t *testing.T) {
		fixture := newSweepReservationNativeFixture(t, "1")
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := updateSweepItemStatus(tx, fixture.item.ID, "reserved"); err != nil {
				return err
			}
			return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
		})
		requireSweepRefusalMessage(t, err,
			"reserved EVM sweep item and active fee hold must exist together",
			"reserved item without hold")
	})

	t.Run("active hold requires reserved item", func(t *testing.T) {
		fixture := newSweepReservationNativeFixture(t, "1")
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := insertSweepFeeReservation(tx, fixture.reservation); err != nil {
				return err
			}
			return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
		})
		requireSweepRefusalMessage(t, err,
			"reserved EVM sweep item and active fee hold must exist together",
			"active hold without reserved item")
	})

	t.Run("partial cancellation is rejected", func(t *testing.T) {
		fixture := newSweepReservationNativeFixture(t, "1")
		if err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := tx.Exec(`
				UPDATE evm_sweep_sessions
				   SET status = 'cancelled', cancelled_by = ?,
				       cancel_reason_code = 'cancelled_before_sign',
				       cancelled_at = ?, updated_at = ?
				 WHERE id = ?
			`, "partial-canceller", now, now, fixture.item.SessionID).Error; err != nil {
				return err
			}
			return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
		})
		requireSweepRefusalMessage(t, err,
			"cancelled EVM sweep session must release holds and terminalize items atomically",
			"partial cancellation")
	})

	// The two below write no session row, so only the checks of the written item can refuse them.
	t.Run("an item enrolled into a cancelled session is refused", func(t *testing.T) {
		fixture := newSweepReservationNativeFixture(t, "1")
		if err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatal(err)
		}
		if err := cancelSweepSession(
			fixture.db, fixture.item.SessionID, fixture.item.ID,
			fixture.reservation.ID, "late-enrolment-canceller",
		); err != nil {
			t.Fatal(err)
		}
		late := newSweepItem(fixture.session, newSweepDepositWallet(t, fixture.db, fixture.asset))
		requireSweepRefusalMessage(t, fixture.db.Omit(clause.Associations).Create(&late).Error,
			"cancelled EVM sweep session must release holds and terminalize items atomically",
			"an item enrolled after its session was cancelled")
	})

	t.Run("a hold released for a cancellation its session never had is refused", func(t *testing.T) {
		fixture := newSweepReservationNativeFixture(t, "1")
		if err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatal(err)
		}
		now := time.Now().UTC().Truncate(time.Microsecond)
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := updateSweepItemStatus(tx, fixture.item.ID, "cancelled"); err != nil {
				return err
			}
			if err := tx.Exec(`
				UPDATE evm_sweep_fee_reservations
				   SET status = 'released', release_reason_code = 'session_cancelled',
				       released_by = 'no-session-canceller', terminal_at = ?, updated_at = ?
				 WHERE id = ?
			`, now, now, fixture.reservation.ID).Error; err != nil {
				return err
			}
			return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
		})
		requireSweepRefusalMessage(t, err,
			"EVM sweep fee hold lifecycle conflicts with item/session evidence",
			"a hold released as cancelled in a session still planned")
	})

	t.Run("terminal evidence is immutable", func(t *testing.T) {
		fixture := newSweepReservationNativeFixture(t, "1")
		if err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatal(err)
		}
		if err := cancelSweepSession(
			fixture.db, fixture.item.SessionID, fixture.item.ID,
			fixture.reservation.ID, "terminal-canceller",
		); err != nil {
			t.Fatal(err)
		}
		// Keyed by message: each table's trigger raises 55000, so only the text shows which one fired.
		for operation, want := range map[string]struct {
			err  error
			want string
		}{
			"session mutation": {fixture.db.Exec(`
				UPDATE evm_sweep_sessions SET created_by = 'changed' WHERE id = ?
			`, fixture.item.SessionID).Error, "terminal EVM sweep sessions are immutable"},
			"item mutation": {fixture.db.Exec(`
				UPDATE evm_sweep_items SET metadata = '{"changed":true}' WHERE id = ?
			`, fixture.item.ID).Error, "terminal EVM sweep items are immutable"},
			"reservation mutation": {fixture.db.Exec(`
				UPDATE evm_sweep_fee_reservations
				   SET updated_at = updated_at + interval '1 microsecond'
				 WHERE id = ?
			`, fixture.reservation.ID).Error, "terminal EVM sweep fee reservations are immutable"},
			"reservation delete": {fixture.db.Exec(`
				DELETE FROM evm_sweep_fee_reservations WHERE id = ?
			`, fixture.reservation.ID).Error, "EVM sweep fee reservations cannot be deleted"},
		} {
			if want.err == nil || !strings.Contains(want.err.Error(), want.want) {
				t.Fatalf("%s error = %T %v, want %q", operation, want.err, want.err, want.want)
			}
		}
	})
}

// A session's own status change is checked against its legs: one on chain keeps it from being cancelled.
func TestEVMSweepSessionCancelledUnderABroadcastLegIsRefused(t *testing.T) {
	t.Parallel()
	fixture, _ := seedBroadcastSweep(t)
	now := time.Now().UTC().Truncate(time.Microsecond)
	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE evm_sweep_sessions
			   SET status = 'cancelled', cancelled_by = 'leg-canceller',
			       cancel_reason_code = 'cancelled_before_sign',
			       cancelled_at = ?, updated_at = ?
			 WHERE id = ?
		`, now, now, fixture.item.SessionID).Error; err != nil {
			return err
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	})
	// The leg check fires before the hold check, so its message names the refusal.
	requireSweepRefusalMessage(t, err,
		"EVM sweep execution, parent, and fee-hold lifecycle must change atomically before signing",
		"cancel a session under a broadcast leg")
}

func TestEVMSweepReservationExactNativeAndERC20Provenance(t *testing.T) {
	t.Parallel()
	t.Run("native maximum fee", func(t *testing.T) {
		fixture := newSweepReservationNativeFixture(t, "1")
		wrongAmount := fixture.reservation
		wrongAmount.ID, wrongAmount.ReservationToken = uuid.New(), uuid.New()
		wrongAmount.Amount = testutil.MustParseExactAmount("0.000022")
		wrongAmount.RawAmount = wrongAmount.Amount.String()
		err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, wrongAmount,
		)
		requireSweepRefusalMessage(t, err,
			"EVM sweep fee reservation amount does not match exact plan maximum",
			"wrong native maximum fee")

		wrongGeneration := fixture.reservation
		wrongGeneration.ID, wrongGeneration.ReservationToken = uuid.New(), uuid.New()
		wrongGeneration.PlanGeneration++
		err = reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, wrongGeneration,
		)
		requireSweepRefusalMessage(t, err,
			"EVM sweep fee reservation native plan provenance is invalid",
			"wrong native plan generation")

		if err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatalf("reserve exact native fee: %v", err)
		}
		assertSweepFeeReservation(t, fixture.db, fixture.reservation)
		assertActiveHold(t, fixture.db, fixture.reservation, "evm_sweep_fee")
	})

	t.Run("ERC-20 root aggregate maximum fee", func(t *testing.T) {
		fixture := newSweepReservationERC20Fixture(t, "1")
		wrongAmount := fixture.reservation
		wrongAmount.ID, wrongAmount.ReservationToken = uuid.New(), uuid.New()
		wrongAmount.Amount = testutil.MustParseExactAmount("0.000000000000106")
		wrongAmount.RawAmount = wrongAmount.Amount.String()
		err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, wrongAmount,
		)
		requireSweepRefusalMessage(t, err,
			"EVM sweep fee reservation amount does not match exact plan maximum",
			"wrong ERC-20 aggregate fee")

		wrongGeneration := fixture.reservation
		wrongGeneration.ID, wrongGeneration.ReservationToken = uuid.New(), uuid.New()
		wrongGeneration.PlanGeneration++
		err = reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, wrongGeneration,
		)
		requireSweepRefusalMessage(t, err,
			"EVM sweep fee reservation ERC-20 plan provenance is invalid",
			"wrong ERC-20 plan generation")

		if err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatalf("reserve exact ERC-20 aggregate fee: %v", err)
		}
		assertSweepFeeReservation(t, fixture.db, fixture.reservation)
		assertActiveHold(t, fixture.db, fixture.reservation, "evm_sweep_fee")
		assertSweepLanes(
			t, fixture.db, fixture.asset.BlockchainID, fixture.item.ID,
			[]string{fixture.plan.SourceAddress, fixture.plan.TreasuryAddress},
		)
	})
}

func TestEVMSweepReservationRejectsFuturePlanEvidence(t *testing.T) {
	t.Parallel()
	t.Run("newer native generation", func(t *testing.T) {
		fixture := newSweepReservationNativeFixture(t, "1")
		if err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatal(err)
		}
		observation := fixture.observation
		observation.ID = uuid.New()
		observation.ConfirmationPolicyID = seedObservationConstraintPolicy(
			t, fixture.db, fixture.asset.BlockchainID,
		)
		observation.ObservedAt = time.Now().UTC().Truncate(time.Microsecond)
		if err := fixture.db.Omit(clause.Associations).Create(&observation).Error; err != nil {
			t.Fatalf("seed future native observation: %v", err)
		}
		plan := fixture.plan
		plan.ID = uuid.New()
		plan.BalanceObservationID = observation.ID
		plan.PlanGeneration++
		plan.PlannedAt = time.Now().UTC().Truncate(time.Microsecond)
		quoteStartedAt := plan.PlannedAt.Add(-time.Second)
		plan.FeeQuoteStartedAt = &quoteStartedAt
		err := fixture.db.Omit(clause.Associations).Create(&plan).Error
		requireSweepRefusalMessage(t, err,
			"EVM sweep fee reservation provenance conflicts with its plan",
			"newer native plan after reservation")
	})

	t.Run("newer ERC-20 generation", func(t *testing.T) {
		fixture := newSweepReservationERC20Fixture(t, "1")
		if err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatal(err)
		}
		observation := fixture.observation
		observation.ID = uuid.New()
		observation.ConfirmationPolicyID = seedObservationConstraintPolicy(
			t, fixture.db, fixture.asset.BlockchainID,
		)
		observation.ObservedAt = time.Now().UTC().Truncate(time.Microsecond)
		if err := fixture.db.Omit(clause.Associations).Create(&observation).Error; err != nil {
			t.Fatalf("seed future ERC-20 observation: %v", err)
		}
		plan := fixture.plan
		plan.ID = uuid.New()
		plan.ERC20BalanceObservationID = observation.ID
		plan.PlanGeneration++
		plan.PlannedAt = time.Now().UTC().Truncate(time.Microsecond)
		quoteStartedAt := plan.PlannedAt.Add(-time.Second)
		plan.FeeQuoteStartedAt = &quoteStartedAt
		err := fixture.db.Omit(clause.Associations).Create(&plan).Error
		requireSweepRefusalMessage(t, err,
			"EVM sweep fee reservation provenance conflicts with its plan",
			"newer ERC-20 plan after reservation")
	})

	t.Run("late ERC-20 leg source", func(t *testing.T) {
		base := newERC20PlanFixture(t)
		if err := base.db.Exec(`
			UPDATE evm_sweep_sessions SET status = 'planned', updated_at = clock_timestamp()
			 WHERE id = ?
		`, base.item.SessionID).Error; err != nil {
			t.Fatal(err)
		}
		plan := newValidERC20Plan(base)
		plan.AggregateMaximumFeeAtomic = testutil.MustParseExactAmount("42000")
		if err := base.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
			t.Fatal(err)
		}
		topUp, transfer := newValidERC20Legs(base, plan)
		if err := base.db.Omit(clause.Associations).Create(&topUp).Error; err != nil {
			t.Fatal(err)
		}
		account := createOutboundAccount(t, base.db, base.asset, base.asset.NativeAssetID)
		creditOutboundAccount(t, base.db, account, testutil.MustParseExactAmount("1"))
		amount, err := ledger.ExactAmountFromAtomic(
			plan.AggregateMaximumFeeAtomic.Coefficient(), 18,
		)
		if err != nil {
			t.Fatal(err)
		}
		reservation := newSweepFeeReservation(
			base.item, account, amount, nil, &plan.ID, plan.PlanGeneration,
		)
		if err := reserveSweepFee(
			base.db, base.item.SessionID, base.item.ID, reservation,
		); err != nil {
			t.Fatalf("reserve before late ERC-20 leg: %v", err)
		}
		err = base.db.Omit(clause.Associations).Create(&transfer).Error
		requireSweepRefusalCode(t, err, "55000", "late ERC-20 leg after reservation")
	})
}

func TestEVMSweepReservationSharedSolvencyAndHoldView(t *testing.T) {
	t.Parallel()
	t.Run("view unions active withdrawal and sweep holds", func(t *testing.T) {
		fixture := newSweepReservationNativeFixture(t, "1")
		if err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatal(err)
		}
		withdrawal, withdrawalReservation := seedWithdrawalHold(
			t, fixture.db, fixture.asset, fixture.account, "0.1", "hold-view-worker",
		)
		var holds []activeHoldRow
		if err := fixture.db.Raw(`
			SELECT project_asset_account_id, amount, raw_amount,
			       hold_kind, hold_id, owner_id
			  FROM active_project_asset_holds
			 WHERE project_asset_account_id = ?
			 ORDER BY hold_kind
		`, fixture.account.ID).Scan(&holds).Error; err != nil {
			t.Fatal(err)
		}
		if len(holds) != 2 ||
			holds[0].HoldKind != "evm_sweep_fee" ||
			holds[0].HoldID != fixture.reservation.ID ||
			holds[0].OwnerID != fixture.item.ID ||
			holds[1].HoldKind != "withdrawal" ||
			holds[1].HoldID != withdrawalReservation.ID ||
			holds[1].OwnerID != withdrawal.ID {
			t.Fatalf("active shared holds = %+v", holds)
		}
		if err := cancelSweepSession(
			fixture.db, fixture.item.SessionID, fixture.item.ID,
			fixture.reservation.ID, "hold-view-canceller",
		); err != nil {
			t.Fatal(err)
		}
		holds = nil
		if err := fixture.db.Raw(`
			SELECT project_asset_account_id, amount, raw_amount,
			       hold_kind, hold_id, owner_id
			  FROM active_project_asset_holds
			 WHERE project_asset_account_id = ?
		`, fixture.account.ID).Scan(&holds).Error; err != nil {
			t.Fatal(err)
		}
		if len(holds) != 1 || holds[0].HoldKind != "withdrawal" {
			t.Fatalf("released sweep hold remained active: %+v", holds)
		}
	})

	t.Run("sweep then withdrawal cannot oversubscribe", func(t *testing.T) {
		fixture := newSweepReservationNativeFixture(t, "0.000025")
		if err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatal(err)
		}
		withdrawal := createOutboundWithdrawal(
			t, fixture.db, fixture.asset, fixture.asset.NativeAssetID, "0.000005",
		)
		const owner = "withdrawal-after-sweep"
		fence := claimOutboundWithdrawal(t, fixture.db, withdrawal.ID, owner)
		reservation := newOutboundReservation(
			fixture.account, withdrawal, models.WithdrawalReservationPurposePrincipal,
			"0.000005", fence, owner,
		)
		err := fixture.db.Omit(clause.Associations).Create(&reservation).Error
		requireSweepRefusalMessage(t, err,
			"insufficient confirmed project asset balance for reservation",
			"withdrawal after sweep oversubscription")
	})

	t.Run("withdrawal then sweep cannot oversubscribe", func(t *testing.T) {
		fixture := newSweepReservationNativeFixture(t, "0.000025")
		seedWithdrawalHold(
			t, fixture.db, fixture.asset, fixture.account,
			"0.000005", "sweep-after-withdrawal",
		)
		err := reserveSweepFee(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		)
		requireSweepRefusalMessage(t, err,
			"insufficient confirmed project asset balance for reservation",
			"sweep after withdrawal oversubscription")
		var status string
		if scanErr := fixture.db.Raw(`
			SELECT status FROM evm_sweep_items WHERE id = ?
		`, fixture.item.ID).Scan(&status).Error; scanErr != nil || status != "queued" {
			t.Fatalf("failed sweep reservation item status = %q err=%v", status, scanErr)
		}
	})
}

func TestEVMSweepReservationActiveLaneUnion(t *testing.T) {
	t.Parallel()
	fixture := newSweepReservationERC20Fixture(t, "1")
	if err := reserveSweepFee(
		fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
	); err != nil {
		t.Fatal(err)
	}

	const owner = "lane-worker"
	withdrawal := createOutboundWithdrawal(
		t, fixture.db, fixture.asset, fixture.asset.TokenAssetID, "1",
	)
	fence := claimOutboundWithdrawal(t, fixture.db, withdrawal.ID, owner)
	now := time.Now().UTC().Truncate(time.Microsecond)
	nonceState := EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID,
		Address:              "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		NextNonce:            testutil.MustParseExactAmount("7"),
		ObservedPendingNonce: testutil.MustParseExactAmount("7"),
		ObservedAt:           now,
		Metadata:             datatypes.JSON([]byte(`{"reservation_test":true}`)),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&nonceState).Error; err != nil {
		t.Fatal(err)
	}
	allocation := EVMNonceAllocation{
		ID: uuid.New(), NonceStateID: nonceState.ID,
		BlockchainID: fixture.asset.BlockchainID, Address: nonceState.Address,
		WithdrawalID: withdrawal.ID, Generation: 1,
		Nonce: testutil.MustParseExactAmount("0"), AllocationFencingToken: 1,
		WithdrawalFencingToken: fence, AllocatedBy: owner,
		Status:   EVMNonceAllocationStatusAllocated,
		Metadata: datatypes.JSON([]byte(`{"reservation_test":true}`)),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&allocation).Error; err != nil {
		t.Fatal(err)
	}

	var sweepAddresses []string
	if err := fixture.db.Raw(`
		SELECT address
		  FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND owner_kind = 'sweep' AND owner_id = ?
		 ORDER BY address
	`, fixture.asset.BlockchainID, fixture.item.ID).Scan(&sweepAddresses).Error; err != nil {
		t.Fatal(err)
	}
	wantSweep := []string{fixture.plan.SourceAddress, fixture.plan.TreasuryAddress}
	sort.Strings(wantSweep)
	if strings.Join(sweepAddresses, ",") != strings.Join(wantSweep, ",") {
		t.Fatalf("sweep address lanes = %v, want %v", sweepAddresses, wantSweep)
	}

	var withdrawalAddresses []string
	if err := fixture.db.Raw(`
		SELECT address
		  FROM active_evm_address_lanes
		 WHERE blockchain_id = ? AND owner_kind = 'withdrawal' AND owner_id = ?
		 ORDER BY address
	`, fixture.asset.BlockchainID, withdrawal.ID).Scan(&withdrawalAddresses).Error; err != nil {
		t.Fatal(err)
	}
	if len(withdrawalAddresses) != 2 ||
		!containsString(withdrawalAddresses, nonceState.Address) {
		t.Fatalf("withdrawal address lanes = %v", withdrawalAddresses)
	}

	if err := cancelSweepSession(
		fixture.db, fixture.item.SessionID, fixture.item.ID,
		fixture.reservation.ID, "lane-union-canceller",
	); err != nil {
		t.Fatal(err)
	}
	assertSweepLanes(t, fixture.db, fixture.asset.BlockchainID, fixture.item.ID, nil)
}

func newSweepReservationNativeFixture(t *testing.T, credit string) sweepReservationNativeFixture {
	t.Helper()
	base := newNativePlanFixture(t)
	plan := newValidNativePlan(base)
	if err := base.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
		t.Fatalf("seed migration 25 native plan: %v", err)
	}
	account := createOutboundAccount(t, base.db, base.asset, base.asset.NativeAssetID)
	creditOutboundAccount(t, base.db, account, testutil.MustParseExactAmount(credit))
	amount, err := ledger.ExactAmountFromAtomic(plan.MaximumFeeAtomic.Coefficient(), 18)
	if err != nil {
		t.Fatal(err)
	}
	reservation := newSweepFeeReservation(
		base.item, account, amount, &plan.ID, nil, plan.PlanGeneration,
	)
	return sweepReservationNativeFixture{
		nativePlanFixture: base,
		account:           account,
		plan:              plan,
		reservation:       reservation,
	}
}

func newSweepReservationERC20Fixture(t *testing.T, credit string) sweepReservationERC20Fixture {
	t.Helper()
	base := newERC20PlanFixture(t)
	if err := base.db.Exec(`
		UPDATE evm_sweep_sessions SET status = 'planned', updated_at = clock_timestamp()
		 WHERE id = ?
	`, base.item.SessionID).Error; err != nil {
		t.Fatalf("mark migration 25 ERC-20 session planned: %v", err)
	}
	plan := newValidERC20Plan(base)
	if err := base.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
		t.Fatalf("seed migration 25 ERC-20 plan: %v", err)
	}
	topUp, transfer := newValidERC20Legs(base, plan)
	if err := base.db.Omit(clause.Associations).Create(&topUp).Error; err != nil {
		t.Fatalf("seed migration 25 ERC-20 top-up leg: %v", err)
	}
	if err := base.db.Omit(clause.Associations).Create(&transfer).Error; err != nil {
		t.Fatalf("seed migration 25 ERC-20 transfer leg: %v", err)
	}
	account := createOutboundAccount(t, base.db, base.asset, base.asset.NativeAssetID)
	creditOutboundAccount(t, base.db, account, testutil.MustParseExactAmount(credit))
	amount, err := ledger.ExactAmountFromAtomic(
		plan.AggregateMaximumFeeAtomic.Coefficient(), 18,
	)
	if err != nil {
		t.Fatal(err)
	}
	reservation := newSweepFeeReservation(
		base.item, account, amount, nil, &plan.ID, plan.PlanGeneration,
	)
	return sweepReservationERC20Fixture{
		erc20PlanFixture: base,
		account:          account,
		plan:             plan,
		topUp:            topUp,
		transfer:         transfer,
		reservation:      reservation,
	}
}

func newSweepFeeReservation(
	item models.EVMSweepItem,
	account models.ProjectAssetAccount,
	amount ledger.ExactAmount,
	nativePlanID, erc20PlanID *uuid.UUID,
	generation int64,
) evmsweep.EVMSweepFeeReservation {
	now := time.Now().UTC().Truncate(time.Microsecond)
	return evmsweep.EVMSweepFeeReservation{
		ID: uuid.New(), EVMSweepItemID: item.ID,
		BlockchainID:          item.BlockchainID,
		NativeChainAssetID:    account.ChainAssetID,
		ProjectAssetAccountID: account.ID,
		NativePlanID:          nativePlanID, ERC20PlanID: erc20PlanID,
		PlanGeneration: generation, Amount: amount, RawAmount: amount.String(),
		ReservationToken: uuid.New(), ReservedBy: "reservation-contract-test",
		Status:    evmsweep.EVMSweepFeeReservationStatusActive,
		CreatedAt: now, UpdatedAt: now,
	}
}

func reserveSweepFee(
	db *gorm.DB,
	sessionID, itemID uuid.UUID,
	reservation evmsweep.EVMSweepFeeReservation,
) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := updateSweepItemStatus(tx, itemID, "reserved"); err != nil {
			return err
		}
		if err := insertSweepFeeReservation(tx, reservation); err != nil {
			return err
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	})
}

func updateSweepItemStatus(db *gorm.DB, itemID uuid.UUID, status string) error {
	result := db.Exec(`
		UPDATE evm_sweep_items SET status = ?, updated_at = clock_timestamp()
		 WHERE id = ?
	`, status, itemID)
	if result.Error != nil {
		return result.Error
	}
	if result.RowsAffected != 1 {
		return fmt.Errorf("update migration 25 item %s affected %d rows", itemID, result.RowsAffected)
	}
	return nil
}

func insertSweepFeeReservation(
	db *gorm.DB,
	reservation evmsweep.EVMSweepFeeReservation,
) error {
	return db.Exec(`
		INSERT INTO evm_sweep_fee_reservations (
			id, evm_sweep_item_id, blockchain_id,
			native_chain_asset_id, project_asset_account_id,
			native_plan_id, erc20_plan_id, plan_generation,
			amount, raw_amount, reservation_token, reserved_by,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, reservation.ID, reservation.EVMSweepItemID,
		reservation.BlockchainID, reservation.NativeChainAssetID,
		reservation.ProjectAssetAccountID, reservation.NativePlanID,
		reservation.ERC20PlanID, reservation.PlanGeneration, reservation.Amount,
		reservation.RawAmount, reservation.ReservationToken, reservation.ReservedBy,
		reservation.Status, reservation.CreatedAt, reservation.UpdatedAt,
	).Error
}

func cancelSweepSession(
	db *gorm.DB,
	sessionID, itemID, reservationID uuid.UUID,
	actor string,
) error {
	now := time.Now().UTC().Truncate(time.Microsecond)
	return db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE evm_sweep_sessions
			   SET status = 'cancelled', cancelled_by = ?,
			       cancel_reason_code = 'cancelled_before_sign',
			       cancelled_at = ?, updated_at = ?
			 WHERE id = ?
		`, actor, now, now, sessionID).Error; err != nil {
			return err
		}
		if err := updateSweepItemStatus(tx, itemID, "cancelled"); err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE evm_sweep_fee_reservations
			   SET status = 'released', release_reason_code = 'session_cancelled',
			       released_by = ?, terminal_at = ?, updated_at = ?
			 WHERE id = ?
		`, actor, now, now, reservationID).Error; err != nil {
			return err
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	})
}

func seedWithdrawalHold(
	t *testing.T,
	db *gorm.DB,
	asset outboundAssetFixture,
	account models.ProjectAssetAccount,
	amount, owner string,
) (models.Withdrawal, WithdrawalReservation) {
	t.Helper()
	withdrawal := createOutboundWithdrawal(t, db, asset, account.ChainAssetID, amount)
	fence := claimOutboundWithdrawal(t, db, withdrawal.ID, owner)
	reservation := newOutboundReservation(
		account, withdrawal, models.WithdrawalReservationPurposePrincipal,
		amount, fence, owner,
	)
	if err := db.Omit(clause.Associations).Create(&reservation).Error; err != nil {
		t.Fatalf("seed migration 25 withdrawal hold: %v", err)
	}
	return withdrawal, reservation
}

func assertSweepFeeReservation(
	t *testing.T,
	db *gorm.DB,
	want evmsweep.EVMSweepFeeReservation,
) {
	t.Helper()
	var got evmsweep.EVMSweepFeeReservation
	if err := db.Raw(`
		SELECT * FROM evm_sweep_fee_reservations WHERE id = ?
	`, want.ID).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	if got.ID != want.ID || got.EVMSweepItemID != want.EVMSweepItemID ||
		got.ProjectAssetAccountID != want.ProjectAssetAccountID ||
		got.PlanGeneration != want.PlanGeneration ||
		got.Amount.Cmp(want.Amount) != 0 || got.RawAmount != want.RawAmount ||
		!equalUUIDPointers(got.NativePlanID, want.NativePlanID) ||
		!equalUUIDPointers(got.ERC20PlanID, want.ERC20PlanID) {
		t.Fatalf("migration 25 reservation = %+v, want %+v", got, want)
	}
}

func assertActiveHold(
	t *testing.T,
	db *gorm.DB,
	want evmsweep.EVMSweepFeeReservation,
	kind string,
) {
	t.Helper()
	var hold activeHoldRow
	result := db.Raw(`
		SELECT project_asset_account_id, amount, raw_amount,
		       hold_kind, hold_id, owner_id
		  FROM active_project_asset_holds
		 WHERE hold_kind = ? AND hold_id = ?
	`, kind, want.ID).Scan(&hold)
	if result.Error != nil || result.RowsAffected != 1 ||
		hold.ProjectAssetAccountID != want.ProjectAssetAccountID ||
		hold.Amount.Cmp(want.Amount) != 0 || hold.RawAmount != want.RawAmount ||
		hold.OwnerID != want.EVMSweepItemID {
		t.Fatalf("migration 25 active hold = %+v rows=%d err=%v",
			hold, result.RowsAffected, result.Error)
	}
}

func requireSweepRefusalCode(t *testing.T, err error, code, operation string) {
	t.Helper()
	if err == nil || postgresCode(err) != code {
		t.Fatalf("%s error = %T %v, want SQLSTATE %s", operation, err, err, code)
	}
}

// For trigger refusals: they share SQLSTATE 23514, so only the message tells them apart.
func requireSweepRefusalMessage(t *testing.T, err error, message, operation string) {
	t.Helper()
	if err == nil || !strings.Contains(err.Error(), message) {
		t.Fatalf("%s error = %T %v, want message %q", operation, err, err, message)
	}
}

func equalUUIDPointers(left, right *uuid.UUID) bool {
	return (left == nil && right == nil) ||
		(left != nil && right != nil && *left == *right)
}

func containsString(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}

func TestEVMSweepReservationRejectsReleaseAfterSessionCancellation(t *testing.T) {
	t.Parallel()
	fixture := newSweepReservationNativeFixture(t, "1")
	if err := reserveSweepFee(
		fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
	); err != nil {
		t.Fatal(err)
	}

	cancelledAt := time.Now().UTC().Truncate(time.Microsecond)
	releasedAt := cancelledAt.Add(time.Second)
	err := fixture.db.Transaction(func(tx *gorm.DB) error {
		if err := tx.Exec(`
			UPDATE evm_sweep_sessions
			   SET status = 'cancelled', cancelled_by = 'chronology-test',
			       cancel_reason_code = 'cancelled_before_sign',
			       cancelled_at = ?, updated_at = ?
			 WHERE id = ?
		`, cancelledAt, cancelledAt, fixture.item.SessionID).Error; err != nil {
			return err
		}
		if err := updateSweepItemStatus(tx, fixture.item.ID, "cancelled"); err != nil {
			return err
		}
		if err := tx.Exec(`
			UPDATE evm_sweep_fee_reservations
			   SET status = 'released', release_reason_code = 'session_cancelled',
			       released_by = 'chronology-test',
			       terminal_at = ?, updated_at = ?
			 WHERE id = ?
		`, releasedAt, releasedAt, fixture.reservation.ID).Error; err != nil {
			return err
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	})
	// terminal_at is a second after session_cancelled_at, so this clause fires, not its atomicity sibling.
	requireSweepRefusalMessage(t, err,
		"EVM sweep fee hold lifecycle conflicts with item/session evidence",
		"release after session cancellation")
}
