package repositories_test

import (
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"testing"
	"time"

	"fiatless/internal/evmsweep"
	"fiatless/internal/ledger"
	"fiatless/internal/models"
	"fiatless/internal/testutil"

	"github.com/ethereum/go-ethereum/core/types"
	"github.com/google/uuid"
	"gorm.io/datatypes"
	"gorm.io/gorm"
	"gorm.io/gorm/clause"
)

type migration25NativeFixture struct {
	nativePlanMigrationFixture
	account     models.ProjectAssetAccount
	plan        models.EVMSweepNativePlan
	reservation evmsweep.EVMSweepFeeReservation
}

type migration25ERC20Fixture struct {
	erc20PlanMigrationFixture
	account     models.ProjectAssetAccount
	plan        models.EVMSweepERC20Plan
	topUp       models.EVMSweepERC20PlanLeg
	transfer    models.EVMSweepERC20PlanLeg
	reservation evmsweep.EVMSweepFeeReservation
}

type migration25HoldRow struct {
	ProjectAssetAccountID uuid.UUID          `gorm:"column:project_asset_account_id"`
	Amount                ledger.ExactAmount `gorm:"column:amount"`
	RawAmount             string             `gorm:"column:raw_amount"`
	HoldKind              string             `gorm:"column:hold_kind"`
	HoldID                uuid.UUID          `gorm:"column:hold_id"`
	OwnerID               uuid.UUID          `gorm:"column:owner_id"`
}

func TestEVMSweepReservationMigration25SchemaAndRoundTrip(t *testing.T) {
	db := testutil.NewPostgresDB(t)
	assertMigration25Schema(t, db)

	testutil.ApplyDownMigrationsFrom(t, db, 25)
	for _, relation := range []string{
		"evm_sweep_fee_reservations",
		"active_project_asset_holds",
		"active_evm_address_lanes",
	} {
		if evmSweepRelationExists(t, db, relation) {
			t.Fatalf("migration 25 down retained %s", relation)
		}
	}
	for _, column := range []string{"cancelled_by", "cancel_reason_code", "cancelled_at"} {
		if evmSweepColumnExists(t, db, "evm_sweep_sessions", column) {
			t.Fatalf("migration 25 down retained evm_sweep_sessions.%s", column)
		}
	}
	assertMigration25LaneIndexPredicate(t, db, false)

	var legacyWithdrawalGuard string
	if err := db.Raw(`
		SELECT pg_get_functiondef('public.validate_new_withdrawal_reservation()'::regprocedure)
	`).Scan(&legacyWithdrawalGuard).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(legacyWithdrawalGuard, "clock_timestamp()") ||
		!strings.Contains(legacyWithdrawalGuard, "FROM withdrawal_reservations") {
		t.Fatalf("migration 25 down did not restore migration 12 withdrawal guard:\n%s",
			legacyWithdrawalGuard)
	}
	var legacyAccountGuard string
	if err := db.Raw(`
		SELECT pg_get_functiondef('public.protect_project_asset_account()'::regprocedure)
	`).Scan(&legacyAccountGuard).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(legacyAccountGuard, "FROM withdrawal_reservations") ||
		strings.Contains(legacyAccountGuard, "active_project_asset_holds") {
		t.Fatalf("migration 25 down did not restore migration 8 account guard:\n%s",
			legacyAccountGuard)
	}

	testutil.ApplyUpMigrationsFrom(t, db, 25)
	assertMigration25Schema(t, db)
}

func TestEVMSweepReservationMigration25DownRefusesEvidence(t *testing.T) {
	t.Run("enabled EVM capability", func(t *testing.T) {
		db := testutil.NewPostgresDB(t)
		fixture := seedOutboundAssetFixture(t, db)
		ensureSweepFixtureEnabled(t, db, fixture)
		err := db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(migration25DownBody(t)).Error
		})
		requireMigration25Code(t, err, "55000", "enabled capability downgrade")
		if !strings.Contains(err.Error(), "EVM sweep capability is enabled") {
			t.Fatalf("enabled capability downgrade error = %v", err)
		}
	})

	t.Run("active reservation", func(t *testing.T) {
		fixture := newMigration25NativeFixture(t, "1")
		if err := reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatalf("seed active migration 25 reservation: %v", err)
		}
		disableSweepFixture(t, fixture.db, fixture.asset)
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(migration25DownBody(t)).Error
		})
		requireMigration25Code(t, err, "55000", "active reservation downgrade")
		if !strings.Contains(err.Error(), "reservation evidence exists") ||
			!evmSweepRelationExists(t, fixture.db, "evm_sweep_fee_reservations") {
			t.Fatalf("active reservation downgrade error = %v", err)
		}
	})

	t.Run("released reservation and cancellation evidence", func(t *testing.T) {
		fixture := newMigration25NativeFixture(t, "1")
		if err := reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatalf("seed migration 25 reservation: %v", err)
		}
		if err := cancelMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID,
			fixture.reservation.ID, "migration25-down-canceller",
		); err != nil {
			t.Fatalf("seed released migration 25 reservation: %v", err)
		}
		disableSweepFixture(t, fixture.db, fixture.asset)
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			return tx.Exec(migration25DownBody(t)).Error
		})
		requireMigration25Code(t, err, "55000", "released reservation downgrade")
		if !strings.Contains(err.Error(), "reservation evidence exists") {
			t.Fatalf("released reservation downgrade error = %v", err)
		}
	})
}

// TestEVMSweepReservationMigration25ReservedSourceMutex pins where the
// source-address mutex actually lives after migration 71.
//
// It used to assert that a reserved item locks its address against every OTHER
// asset through uq_evm_sweep_items_active_lane, and that was the defect: the
// index carried no asset, so one asset's round wrote every other asset's item
// off as a terminal address_lane_busy skip, with no fairness rule and no retry.
//
// The exclusion that matters — two legs signing from one account at once — was
// never that index's. It is validate_new_evm_sweep_fee_reservation's, over
// active_evm_address_lanes, and it releases the moment the hold does. So the
// contender is now ENROLLED beside the reserved item while the address stays
// occupied for signing, and the occupation ends with the hold.
func TestEVMSweepReservationMigration25ReservedSourceMutex(t *testing.T) {
	fixture := newMigration25NativeFixture(t, "1")
	if err := reserveMigration25(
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

	if err := cancelMigration25(
		fixture.db, fixture.item.SessionID, fixture.item.ID,
		fixture.reservation.ID, "migration25-lane-canceller",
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

func TestEVMSweepReservationMigration25DeferredLifecycle(t *testing.T) {
	t.Run("reserved item requires active hold", func(t *testing.T) {
		fixture := newMigration25NativeFixture(t, "1")
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := updateMigration25Item(tx, fixture.item.ID, "reserved"); err != nil {
				return err
			}
			return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
		})
		requireMigration25Code(t, err, "23514", "reserved item without hold")
	})

	t.Run("active hold requires reserved item", func(t *testing.T) {
		fixture := newMigration25NativeFixture(t, "1")
		err := fixture.db.Transaction(func(tx *gorm.DB) error {
			if err := insertMigration25Reservation(tx, fixture.reservation); err != nil {
				return err
			}
			return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
		})
		requireMigration25Code(t, err, "23514", "active hold without reserved item")
	})

	t.Run("partial cancellation is rejected", func(t *testing.T) {
		fixture := newMigration25NativeFixture(t, "1")
		if err := reserveMigration25(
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
		requireMigration25Code(t, err, "23514", "partial cancellation")
	})

	t.Run("terminal evidence is immutable", func(t *testing.T) {
		fixture := newMigration25NativeFixture(t, "1")
		if err := reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatal(err)
		}
		if err := cancelMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID,
			fixture.reservation.ID, "terminal-canceller",
		); err != nil {
			t.Fatal(err)
		}
		for operation, err := range map[string]error{
			"session mutation": fixture.db.Exec(`
				UPDATE evm_sweep_sessions SET created_by = 'changed' WHERE id = ?
			`, fixture.item.SessionID).Error,
			"item mutation": fixture.db.Exec(`
				UPDATE evm_sweep_items SET metadata = '{"changed":true}' WHERE id = ?
			`, fixture.item.ID).Error,
			"reservation mutation": fixture.db.Exec(`
				UPDATE evm_sweep_fee_reservations
				   SET updated_at = updated_at + interval '1 microsecond'
				 WHERE id = ?
			`, fixture.reservation.ID).Error,
			"reservation delete": fixture.db.Exec(`
				DELETE FROM evm_sweep_fee_reservations WHERE id = ?
			`, fixture.reservation.ID).Error,
		} {
			requireMigration25Code(t, err, "55000", operation)
		}
	})
}

func TestEVMSweepReservationMigration25ExactNativeAndERC20Provenance(t *testing.T) {
	t.Run("native maximum fee", func(t *testing.T) {
		fixture := newMigration25NativeFixture(t, "1")
		wrongAmount := fixture.reservation
		wrongAmount.ID, wrongAmount.ReservationToken = uuid.New(), uuid.New()
		wrongAmount.Amount = ledger.MustParseExactAmount("0.000022")
		wrongAmount.RawAmount = wrongAmount.Amount.String()
		err := reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, wrongAmount,
		)
		requireMigration25Code(t, err, "23514", "wrong native maximum fee")

		wrongGeneration := fixture.reservation
		wrongGeneration.ID, wrongGeneration.ReservationToken = uuid.New(), uuid.New()
		wrongGeneration.PlanGeneration++
		err = reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, wrongGeneration,
		)
		requireMigration25Code(t, err, "23514", "wrong native plan generation")

		if err := reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatalf("reserve exact native fee: %v", err)
		}
		assertMigration25Reservation(t, fixture.db, fixture.reservation)
		assertMigration25Hold(t, fixture.db, fixture.reservation, "evm_sweep_fee")
	})

	t.Run("ERC-20 root aggregate maximum fee", func(t *testing.T) {
		fixture := newMigration25ERC20Fixture(t, "1")
		wrongAmount := fixture.reservation
		wrongAmount.ID, wrongAmount.ReservationToken = uuid.New(), uuid.New()
		wrongAmount.Amount = ledger.MustParseExactAmount("0.000000000000106")
		wrongAmount.RawAmount = wrongAmount.Amount.String()
		err := reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, wrongAmount,
		)
		requireMigration25Code(t, err, "23514", "wrong ERC-20 aggregate fee")

		wrongGeneration := fixture.reservation
		wrongGeneration.ID, wrongGeneration.ReservationToken = uuid.New(), uuid.New()
		wrongGeneration.PlanGeneration++
		err = reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, wrongGeneration,
		)
		requireMigration25Code(t, err, "23514", "wrong ERC-20 plan generation")

		if err := reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatalf("reserve exact ERC-20 aggregate fee: %v", err)
		}
		assertMigration25Reservation(t, fixture.db, fixture.reservation)
		assertMigration25Hold(t, fixture.db, fixture.reservation, "evm_sweep_fee")
		assertSweepLanes(
			t, fixture.db, fixture.asset.BlockchainID, fixture.item.ID,
			[]string{fixture.plan.SourceAddress, fixture.plan.TreasuryAddress},
		)
	})
}

func TestEVMSweepReservationMigration25RejectsFuturePlanEvidence(t *testing.T) {
	t.Run("newer native generation", func(t *testing.T) {
		fixture := newMigration25NativeFixture(t, "1")
		if err := reserveMigration25(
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
		requireMigration25Code(t, err, "23514", "newer native plan after reservation")
	})

	t.Run("newer ERC-20 generation", func(t *testing.T) {
		fixture := newMigration25ERC20Fixture(t, "1")
		if err := reserveMigration25(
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
		requireMigration25Code(t, err, "23514", "newer ERC-20 plan after reservation")
	})

	t.Run("late ERC-20 leg source", func(t *testing.T) {
		base := newERC20PlanMigrationFixture(t)
		if err := base.db.Exec(`
			UPDATE evm_sweep_sessions SET status = 'planned', updated_at = clock_timestamp()
			 WHERE id = ?
		`, base.item.SessionID).Error; err != nil {
			t.Fatal(err)
		}
		plan := newValidERC20PlanForMigrationTest(base)
		plan.AggregateMaximumFeeAtomic = ledger.MustParseExactAmount("42000")
		if err := base.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
			t.Fatal(err)
		}
		topUp, transfer := newValidERC20LegsForMigrationTest(base, plan)
		if err := base.db.Omit(clause.Associations).Create(&topUp).Error; err != nil {
			t.Fatal(err)
		}
		account := createOutboundAccount(t, base.db, base.asset, base.asset.NativeAssetID)
		creditOutboundAccount(t, base.db, account, ledger.MustParseExactAmount("1"))
		amount, err := ledger.ExactAmountFromAtomic(
			plan.AggregateMaximumFeeAtomic.Coefficient(), 18,
		)
		if err != nil {
			t.Fatal(err)
		}
		reservation := newMigration25Reservation(
			base.item, account, amount, nil, &plan.ID, plan.PlanGeneration,
		)
		if err := reserveMigration25(
			base.db, base.item.SessionID, base.item.ID, reservation,
		); err != nil {
			t.Fatalf("reserve before late ERC-20 leg: %v", err)
		}
		err = base.db.Omit(clause.Associations).Create(&transfer).Error
		requireMigration25Code(t, err, "55000", "late ERC-20 leg after reservation")
	})
}

func TestEVMSweepReservationMigration25SharedSolvencyAndHoldView(t *testing.T) {
	t.Run("view unions active withdrawal and sweep holds", func(t *testing.T) {
		fixture := newMigration25NativeFixture(t, "1")
		if err := reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatal(err)
		}
		withdrawal, withdrawalReservation := seedMigration25WithdrawalHold(
			t, fixture.db, fixture.asset, fixture.account, "0.1", "hold-view-worker",
		)
		var holds []migration25HoldRow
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
		if err := cancelMigration25(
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
		fixture := newMigration25NativeFixture(t, "0.000025")
		if err := reserveMigration25(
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
		requireMigration25Code(t, err, "23514", "withdrawal after sweep oversubscription")
	})

	t.Run("withdrawal then sweep cannot oversubscribe", func(t *testing.T) {
		fixture := newMigration25NativeFixture(t, "0.000025")
		seedMigration25WithdrawalHold(
			t, fixture.db, fixture.asset, fixture.account,
			"0.000005", "sweep-after-withdrawal",
		)
		err := reserveMigration25(
			fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		)
		requireMigration25Code(t, err, "23514", "sweep after withdrawal oversubscription")
		var status string
		if scanErr := fixture.db.Raw(`
			SELECT status FROM evm_sweep_items WHERE id = ?
		`, fixture.item.ID).Scan(&status).Error; scanErr != nil || status != "queued" {
			t.Fatalf("failed sweep reservation item status = %q err=%v", status, scanErr)
		}
	})
}

func TestEVMSweepReservationMigration25ActiveLaneUnion(t *testing.T) {
	fixture := newMigration25ERC20Fixture(t, "1")
	if err := reserveMigration25(
		fixture.db, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
	); err != nil {
		t.Fatal(err)
	}

	const owner = "migration25-lane-worker"
	withdrawal := createOutboundWithdrawal(
		t, fixture.db, fixture.asset, fixture.asset.TokenAssetID, "1",
	)
	fence := claimOutboundWithdrawal(t, fixture.db, withdrawal.ID, owner)
	now := time.Now().UTC().Truncate(time.Microsecond)
	nonceState := models.EVMAccountNonceState{
		ID: uuid.New(), BlockchainID: fixture.asset.BlockchainID,
		Address:              "0xaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
		NextNonce:            ledger.MustParseExactAmount("7"),
		ObservedPendingNonce: ledger.MustParseExactAmount("7"),
		ObservedAt:           now,
		Metadata:             datatypes.JSON([]byte(`{"migration25":true}`)),
	}
	if err := fixture.db.Omit(clause.Associations).Create(&nonceState).Error; err != nil {
		t.Fatal(err)
	}
	allocation := models.EVMNonceAllocation{
		ID: uuid.New(), NonceStateID: nonceState.ID,
		BlockchainID: fixture.asset.BlockchainID, Address: nonceState.Address,
		WithdrawalID: withdrawal.ID, Generation: 1,
		Nonce: ledger.MustParseExactAmount("0"), AllocationFencingToken: 1,
		WithdrawalFencingToken: fence, AllocatedBy: owner,
		Status:   models.EVMNonceAllocationStatusAllocated,
		Metadata: datatypes.JSON([]byte(`{"migration25":true}`)),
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
		!containsMigration25String(withdrawalAddresses, nonceState.Address) {
		t.Fatalf("withdrawal address lanes = %v", withdrawalAddresses)
	}

	if err := cancelMigration25(
		fixture.db, fixture.item.SessionID, fixture.item.ID,
		fixture.reservation.ID, "lane-union-canceller",
	); err != nil {
		t.Fatal(err)
	}
	assertSweepLanes(t, fixture.db, fixture.asset.BlockchainID, fixture.item.ID, nil)
}

func TestEVMSweepReservationMigration25ExactACLAndWriterPath(t *testing.T) {
	db := testutil.NewPostgresDB(t)

	for _, relation := range []string{"active_project_asset_holds", "active_evm_address_lanes"} {
		if !migration25TablePrivilege(t, db, testutil.PostgresRuntimeRole, relation, "SELECT") {
			t.Fatalf("runtime lacks SELECT on %s", relation)
		}
	}
	if migration25TablePrivilege(
		t, db, testutil.PostgresRuntimeRole, "evm_sweep_fee_reservations", "SELECT",
	) {
		t.Fatal("generic runtime can read sweep reservation base evidence")
	}
	for _, role := range []string{testutil.PostgresRuntimeRole, testutil.PostgresAdminRole} {
		for _, relation := range []string{
			"evm_sweep_fee_reservations",
			"active_project_asset_holds",
			"active_evm_address_lanes",
		} {
			if role == testutil.PostgresRuntimeRole && relation != "evm_sweep_fee_reservations" {
				continue
			}
			if migration25TablePrivilege(t, db, role, relation, "SELECT") {
				t.Fatalf("%s unexpectedly reads %s", role, relation)
			}
		}
	}
	for _, relation := range []string{
		"evm_sweep_fee_reservations",
		"active_project_asset_holds",
		"active_evm_address_lanes",
		"project_asset_accounts",
		"project_asset_postings",
	} {
		if !migration25TablePrivilege(
			t, db, testutil.PostgresSweepWriter, relation, "SELECT",
		) {
			t.Fatalf("sweep writer lacks SELECT on %s", relation)
		}
	}

	assertMigration25RoleColumns(t, db, "evm_sweep_fee_reservations", "INSERT", []string{
		"amount", "blockchain_id", "created_at", "erc20_plan_id",
		"evm_sweep_item_id", "id", "native_chain_asset_id", "native_plan_id",
		"plan_generation", "project_asset_account_id", "project_id", "raw_amount",
		"reservation_token", "reserved_by", "status", "updated_at",
	})
	// settlement_posting_id is granted by migration 28 so a consumed hold can
	// point at its exact native-fee posting.
	assertMigration25RoleColumns(t, db, "evm_sweep_fee_reservations", "UPDATE", []string{
		"release_reason_code", "released_by", "settlement_posting_id", "status",
		"terminal_at", "updated_at",
	})
	assertMigration25RoleColumns(t, db, "project_asset_accounts", "UPDATE", []string{"id"})

	if !migration25FunctionPrivilege(
		t, db, testutil.PostgresSweepWriter,
		"public.acquire_evm_address_lane_lock(uuid,text)",
	) {
		t.Fatal("sweep writer lacks shared EVM address-lane helper execution")
	}
	for _, role := range []string{
		testutil.PostgresRuntimeRole,
		testutil.PostgresAdminRole,
	} {
		if migration25FunctionPrivilege(
			t, db, role, "public.acquire_evm_address_lane_lock(uuid,text)",
		) {
			t.Fatalf("%s can execute shared EVM address-lane helper", role)
		}
	}
	if !migration25FunctionPrivilege(
		t, db, testutil.PostgresSweepWriter,
		"public.assert_evm_sweep_reservation_consistency(uuid)",
	) {
		t.Fatal("sweep writer lacks nested invoker consistency privilege")
	}
	for _, relation := range []string{
		"evm_sweep_fee_reservations",
		"active_project_asset_holds",
		"active_evm_address_lanes",
	} {
		if migration25PublicTablePrivilege(t, db, relation) {
			t.Fatalf("PUBLIC has migration 25 relation privilege on %s", relation)
		}
	}
	if migration25PublicFunctionPrivilege(
		t, db, "public.acquire_evm_address_lane_lock(uuid,text)",
	) {
		t.Fatal("PUBLIC can execute shared EVM address-lane helper")
	}

	fixture := newMigration25NativeFixture(t, "1")
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresSweepWriter, func(writer *gorm.DB) {
		if err := reserveMigration25(
			writer, fixture.item.SessionID, fixture.item.ID, fixture.reservation,
		); err != nil {
			t.Fatalf("writer reserve path: %v", err)
		}
		if err := writer.Transaction(func(tx *gorm.DB) error {
			var row struct {
				ID uuid.UUID `gorm:"column:id"`
			}
			if err := tx.Raw(`
				SELECT id FROM project_asset_accounts WHERE id = ? FOR UPDATE
			`, fixture.account.ID).Scan(&row).Error; err != nil {
				return err
			}
			if row.ID != fixture.account.ID {
				return fmt.Errorf("writer lock ticket returned %s", row.ID)
			}
			return nil
		}); err != nil {
			t.Fatalf("writer account lock ticket: %v", err)
		}
		err := writer.Exec(`
			UPDATE project_asset_accounts SET id = id WHERE false
		`).Error
		requireMigration25Code(t, err, "42501", "writer direct lock-ticket update")
		err = writer.Exec(`
			UPDATE evm_sweep_fee_reservations SET amount = amount WHERE id = ?
		`, fixture.reservation.ID).Error
		requireMigration25Code(t, err, "42501", "writer reservation identity update")
		if err := cancelMigration25(
			writer, fixture.item.SessionID, fixture.item.ID,
			fixture.reservation.ID, "writer-canceller",
		); err != nil {
			t.Fatalf("writer cancel path: %v", err)
		}
	})

	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresRuntimeRole, func(runtimeDB *gorm.DB) {
		if err := runtimeDB.Raw("SELECT count(*) FROM active_project_asset_holds").
			Scan(new(int64)).Error; err != nil {
			t.Fatalf("runtime active hold projection: %v", err)
		}
		err := runtimeDB.Raw("SELECT count(*) FROM evm_sweep_fee_reservations").
			Scan(new(int64)).Error
		requireMigration25Code(t, err, "42501", "runtime reservation base read")
	})
	testutil.WithPostgresRole(t, fixture.db, testutil.PostgresAdminRole, func(admin *gorm.DB) {
		err := admin.Raw("SELECT count(*) FROM active_project_asset_holds").
			Scan(new(int64)).Error
		requireMigration25Code(t, err, "42501", "admin active hold projection read")
	})
}

func TestEVMSweepReservationMigration25GoOwnerRunsAsWriter(t *testing.T) {
	t.Run("native reserve and cancel", func(t *testing.T) {
		fixture := newNativeObservationFixture(t, "2")
		account := createOutboundAccount(
			t, fixture.db, fixture.asset, fixture.asset.NativeAssetID,
		)
		creditOutboundAccount(t, fixture.db, account, ledger.MustParseExactAmount("1"))
		observation := observeNativePlanningBalance(
			t, fixture, big.NewInt(1_500_000_000_000_000_000),
		)
		network := nativePlanningNetwork(
			t, fixture, "migration25-writer-native-rpc", &fakeNativePlanningNode{
				chainID: big.NewInt(8453),
				header: &types.Header{
					Number: big.NewInt(observation.BlockPosition),
				},
				gasEstimate: 21_000,
				gasPrice:    big.NewInt(2),
			},
		)
		request := reserveRequest(fixture.item.ID, observation.ID)

		testutil.WithPostgresRole(
			t, fixture.db, testutil.PostgresSweepWriter,
			func(writer *gorm.DB) {
				store, err := evmsweep.NewStore(writer, sweepPolicySet(t, fixture.asset))
				if err != nil {
					t.Fatal(err)
				}
				reservation, replayed, err := store.ReserveLatestNativePlan(
					t.Context(), request, network,
				)
				if err != nil || replayed || reservation.NativePlanID == nil ||
					reservation.ERC20PlanID != nil {
					t.Fatalf("writer native reserve = %+v replayed=%t err=%v",
						reservation, replayed, err)
				}
				cancellation, replayed, err := store.CancelBeforeSign(
					t.Context(), fixture.item.SessionID, "migration25-writer-native-cancel",
				)
				if err != nil || replayed ||
					cancellation.CancelReasonCode != "cancelled_before_sign" {
					t.Fatalf("writer native cancel = %+v replayed=%t err=%v",
						cancellation, replayed, err)
				}
			},
		)
	})

	t.Run("ERC-20 reserve and cancel", func(t *testing.T) {
		fixture := newERC20ObservationFixture(t, "2", "0.00000000000004")
		account := createOutboundAccount(
			t, fixture.db, fixture.asset, fixture.asset.NativeAssetID,
		)
		creditOutboundAccount(t, fixture.db, account, ledger.MustParseExactAmount("1"))
		observation := observeERC20PlanningBalances(
			t, fixture, big.NewInt(2_000_000), big.NewInt(40_000),
		)
		network := erc20PlanningNetwork(
			t, fixture, "migration25-writer-erc20-rpc", &fakeERC20PlanningNode{
				chainID:        big.NewInt(8453),
				headerPosition: observation.BlockPosition,
				gasEstimates:   []uint64{65_000, 21_000},
				gasPrice:       big.NewInt(2),
			}, erc20PlanningPolicy(),
		)
		request := reserveRequest(fixture.item.ID, observation.ID)

		testutil.WithPostgresRole(
			t, fixture.db, testutil.PostgresSweepWriter,
			func(writer *gorm.DB) {
				store, err := evmsweep.NewStore(writer, sweepPolicySet(t, fixture.asset))
				if err != nil {
					t.Fatal(err)
				}
				reservation, replayed, err := store.ReserveLatestERC20Plan(
					t.Context(), request, network,
				)
				if err != nil || replayed || reservation.NativePlanID != nil ||
					reservation.ERC20PlanID == nil {
					t.Fatalf("writer ERC-20 reserve = %+v replayed=%t err=%v",
						reservation, replayed, err)
				}
				cancellation, replayed, err := store.CancelBeforeSign(
					t.Context(), fixture.item.SessionID, "migration25-writer-erc20-cancel",
				)
				if err != nil || replayed ||
					cancellation.CancelReasonCode != "cancelled_before_sign" {
					t.Fatalf("writer ERC-20 cancel = %+v replayed=%t err=%v",
						cancellation, replayed, err)
				}
			},
		)
	})
}

func newMigration25NativeFixture(t *testing.T, credit string) migration25NativeFixture {
	t.Helper()
	base := newNativePlanMigrationFixture(t)
	plan := newValidNativePlanForMigrationTest(base)
	if err := base.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
		t.Fatalf("seed migration 25 native plan: %v", err)
	}
	account := createOutboundAccount(t, base.db, base.asset, base.asset.NativeAssetID)
	creditOutboundAccount(t, base.db, account, ledger.MustParseExactAmount(credit))
	amount, err := ledger.ExactAmountFromAtomic(plan.MaximumFeeAtomic.Coefficient(), 18)
	if err != nil {
		t.Fatal(err)
	}
	reservation := newMigration25Reservation(
		base.item, account, amount, &plan.ID, nil, plan.PlanGeneration,
	)
	return migration25NativeFixture{
		nativePlanMigrationFixture: base,
		account:                    account,
		plan:                       plan,
		reservation:                reservation,
	}
}

func newMigration25ERC20Fixture(t *testing.T, credit string) migration25ERC20Fixture {
	t.Helper()
	base := newERC20PlanMigrationFixture(t)
	if err := base.db.Exec(`
		UPDATE evm_sweep_sessions SET status = 'planned', updated_at = clock_timestamp()
		 WHERE id = ?
	`, base.item.SessionID).Error; err != nil {
		t.Fatalf("mark migration 25 ERC-20 session planned: %v", err)
	}
	plan := newValidERC20PlanForMigrationTest(base)
	if err := base.db.Omit(clause.Associations).Create(&plan).Error; err != nil {
		t.Fatalf("seed migration 25 ERC-20 plan: %v", err)
	}
	topUp, transfer := newValidERC20LegsForMigrationTest(base, plan)
	if err := base.db.Omit(clause.Associations).Create(&topUp).Error; err != nil {
		t.Fatalf("seed migration 25 ERC-20 top-up leg: %v", err)
	}
	if err := base.db.Omit(clause.Associations).Create(&transfer).Error; err != nil {
		t.Fatalf("seed migration 25 ERC-20 transfer leg: %v", err)
	}
	account := createOutboundAccount(t, base.db, base.asset, base.asset.NativeAssetID)
	creditOutboundAccount(t, base.db, account, ledger.MustParseExactAmount(credit))
	amount, err := ledger.ExactAmountFromAtomic(
		plan.AggregateMaximumFeeAtomic.Coefficient(), 18,
	)
	if err != nil {
		t.Fatal(err)
	}
	reservation := newMigration25Reservation(
		base.item, account, amount, nil, &plan.ID, plan.PlanGeneration,
	)
	return migration25ERC20Fixture{
		erc20PlanMigrationFixture: base,
		account:                   account,
		plan:                      plan,
		topUp:                     topUp,
		transfer:                  transfer,
		reservation:               reservation,
	}
}

func newMigration25Reservation(
	item models.EVMSweepItem,
	account models.ProjectAssetAccount,
	amount ledger.ExactAmount,
	nativePlanID, erc20PlanID *uuid.UUID,
	generation int64,
) evmsweep.EVMSweepFeeReservation {
	now := time.Now().UTC().Truncate(time.Microsecond)
	return evmsweep.EVMSweepFeeReservation{
		ID: uuid.New(), EVMSweepItemID: item.ID,
		ProjectID: item.ProjectID, BlockchainID: item.BlockchainID,
		NativeChainAssetID:    account.ChainAssetID,
		ProjectAssetAccountID: account.ID,
		NativePlanID:          nativePlanID, ERC20PlanID: erc20PlanID,
		PlanGeneration: generation, Amount: amount, RawAmount: amount.String(),
		ReservationToken: uuid.New(), ReservedBy: "migration25-contract-test",
		Status:    evmsweep.EVMSweepFeeReservationStatusActive,
		CreatedAt: now, UpdatedAt: now,
	}
}

func reserveMigration25(
	db *gorm.DB,
	sessionID, itemID uuid.UUID,
	reservation evmsweep.EVMSweepFeeReservation,
) error {
	return db.Transaction(func(tx *gorm.DB) error {
		if err := updateMigration25Item(tx, itemID, "reserved"); err != nil {
			return err
		}
		if err := insertMigration25Reservation(tx, reservation); err != nil {
			return err
		}
		return tx.Exec("SET CONSTRAINTS ALL IMMEDIATE").Error
	})
}

func updateMigration25Item(db *gorm.DB, itemID uuid.UUID, status string) error {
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

func insertMigration25Reservation(
	db *gorm.DB,
	reservation evmsweep.EVMSweepFeeReservation,
) error {
	return db.Exec(`
		INSERT INTO evm_sweep_fee_reservations (
			id, evm_sweep_item_id, project_id, blockchain_id,
			native_chain_asset_id, project_asset_account_id,
			native_plan_id, erc20_plan_id, plan_generation,
			amount, raw_amount, reservation_token, reserved_by,
			status, created_at, updated_at
		) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
	`, reservation.ID, reservation.EVMSweepItemID, reservation.ProjectID,
		reservation.BlockchainID, reservation.NativeChainAssetID,
		reservation.ProjectAssetAccountID, reservation.NativePlanID,
		reservation.ERC20PlanID, reservation.PlanGeneration, reservation.Amount,
		reservation.RawAmount, reservation.ReservationToken, reservation.ReservedBy,
		reservation.Status, reservation.CreatedAt, reservation.UpdatedAt,
	).Error
}

func cancelMigration25(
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
		if err := updateMigration25Item(tx, itemID, "cancelled"); err != nil {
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

func seedMigration25WithdrawalHold(
	t *testing.T,
	db *gorm.DB,
	asset outboundAssetFixture,
	account models.ProjectAssetAccount,
	amount, owner string,
) (models.Withdrawal, models.WithdrawalReservation) {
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

func assertMigration25Reservation(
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
		!equalMigration25UUIDPointers(got.NativePlanID, want.NativePlanID) ||
		!equalMigration25UUIDPointers(got.ERC20PlanID, want.ERC20PlanID) {
		t.Fatalf("migration 25 reservation = %+v, want %+v", got, want)
	}
}

func assertMigration25Hold(
	t *testing.T,
	db *gorm.DB,
	want evmsweep.EVMSweepFeeReservation,
	kind string,
) {
	t.Helper()
	var hold migration25HoldRow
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

func assertMigration25Schema(t *testing.T, db *gorm.DB) {
	t.Helper()
	for _, relation := range []string{
		"evm_sweep_fee_reservations",
		"active_project_asset_holds",
		"active_evm_address_lanes",
	} {
		if !evmSweepRelationExists(t, db, relation) {
			t.Fatalf("migration 25 relation %s is missing", relation)
		}
	}
	wantColumns := []string{
		"id", "evm_sweep_item_id", "project_id", "blockchain_id",
		"native_chain_asset_id", "project_asset_account_id", "native_plan_id",
		"erc20_plan_id", "plan_generation", "amount", "raw_amount",
		"reservation_token", "reserved_by", "status", "release_reason_code",
		"released_by", "terminal_at", "created_at", "updated_at",
		// Appended by migration 28 for the consumed-hold posting link.
		"settlement_posting_id",
	}
	var gotColumns []string
	if err := db.Raw(`
		SELECT column_name
		  FROM information_schema.columns
		 WHERE table_schema = 'public'
		   AND table_name = 'evm_sweep_fee_reservations'
		 ORDER BY ordinal_position
	`).Scan(&gotColumns).Error; err != nil {
		t.Fatal(err)
	}
	if strings.Join(gotColumns, ",") != strings.Join(wantColumns, ",") {
		t.Fatalf("migration 25 reservation columns = %v, want %v", gotColumns, wantColumns)
	}
	for _, column := range []string{"cancelled_by", "cancel_reason_code", "cancelled_at"} {
		if !evmSweepColumnExists(t, db, "evm_sweep_sessions", column) {
			t.Fatalf("migration 25 session column %s is missing", column)
		}
	}
	for _, constraint := range []string{
		"ck_evm_sweep_sessions_cancellation",
		"uq_evm_sweep_items_id_project_network",
		"uq_evm_sweep_fee_reservations_item",
		"fk_evm_sweep_fee_reservations_item",
		"fk_evm_sweep_fee_reservations_native_asset",
		"fk_evm_sweep_fee_reservations_account",
		"fk_evm_sweep_fee_reservations_native_plan",
		"fk_evm_sweep_fee_reservations_erc20_plan",
		"ck_evm_sweep_fee_reservations_plan",
		"ck_evm_sweep_fee_reservations_lifecycle",
	} {
		if !evmSweepConstraintExists(t, db, constraint) {
			t.Fatalf("migration 25 constraint %s is missing", constraint)
		}
	}
	for _, routine := range []string{
		"acquire_evm_address_lane_lock(uuid,text)",
		"protect_evm_sweep_session_pre_sign_lifecycle()",
		"protect_evm_sweep_item_pre_sign_lifecycle()",
		"validate_new_evm_sweep_fee_reservation()",
		"protect_evm_sweep_fee_reservation()",
		"assert_evm_sweep_reservation_consistency(uuid)",
		"check_evm_sweep_reservation_consistency()",
	} {
		var exists bool
		if err := db.Raw("SELECT to_regprocedure(?) IS NOT NULL", routine).
			Scan(&exists).Error; err != nil || !exists {
			t.Fatalf("migration 25 routine %s exists=%t err=%v", routine, exists, err)
		}
	}
	wantDeferredTriggers := []string{
		"evm_sweep_sessions_reservation_consistency",
		"evm_sweep_items_reservation_consistency",
		"evm_sweep_fee_reservations_consistency",
		"evm_sweep_native_plans_reservation_consistency",
		"evm_sweep_erc20_plans_reservation_consistency",
		"evm_sweep_erc20_plan_legs_reservation_consistency",
	}
	var gotDeferredTriggers []string
	if err := db.Raw(`
		SELECT tgname
		  FROM pg_trigger
		 WHERE tgname IN ?
		   AND tgdeferrable AND tginitdeferred
		 ORDER BY tgname
	`, wantDeferredTriggers).Scan(&gotDeferredTriggers).Error; err != nil {
		t.Fatal(err)
	}
	sort.Strings(wantDeferredTriggers)
	if strings.Join(gotDeferredTriggers, ",") != strings.Join(wantDeferredTriggers, ",") {
		t.Fatalf("migration 25 deferred triggers = %v, want %v",
			gotDeferredTriggers, wantDeferredTriggers)
	}
	assertMigration25LaneIndexPredicate(t, db, true)
}

func assertMigration25LaneIndexPredicate(t *testing.T, db *gorm.DB, reserved bool) {
	t.Helper()
	var predicate string
	if err := db.Raw(`
		SELECT pg_get_expr(index_definition.indpred, index_definition.indrelid)
		  FROM pg_index AS index_definition
		  JOIN pg_class AS index_relation
		    ON index_relation.oid = index_definition.indexrelid
		 WHERE index_relation.relname = 'uq_evm_sweep_items_active_lane'
	`).Scan(&predicate).Error; err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(predicate, "queued") ||
		(strings.Contains(predicate, "reserved") != reserved) {
		t.Fatalf("migration 25 lane index predicate = %q, reserved=%t",
			predicate, reserved)
	}
}

func assertMigration25RoleColumns(
	t *testing.T,
	db *gorm.DB,
	table, privilege string,
	want []string,
) {
	t.Helper()
	var got []string
	if err := db.Raw(`
		SELECT column_name
		  FROM information_schema.column_privileges
		 WHERE table_schema = 'public' AND table_name = ?
		   AND grantee = ? AND privilege_type = ?
		 ORDER BY column_name
	`, table, testutil.PostgresSweepWriter, privilege).Scan(&got).Error; err != nil {
		t.Fatal(err)
	}
	sort.Strings(want)
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("writer %s columns on %s = %v, want %v",
			privilege, table, got, want)
	}
}

func migration25TablePrivilege(
	t *testing.T,
	db *gorm.DB,
	role, relation, privilege string,
) bool {
	t.Helper()
	var allowed bool
	if err := db.Raw(`
		SELECT has_table_privilege(?, 'public.' || ?, ?)
	`, role, relation, privilege).Scan(&allowed).Error; err != nil {
		t.Fatal(err)
	}
	return allowed
}

func migration25FunctionPrivilege(
	t *testing.T,
	db *gorm.DB,
	role, routine string,
) bool {
	t.Helper()
	var allowed bool
	if err := db.Raw(`
		SELECT has_function_privilege(?, ?, 'EXECUTE')
	`, role, routine).Scan(&allowed).Error; err != nil {
		t.Fatal(err)
	}
	return allowed
}

func migration25PublicTablePrivilege(
	t *testing.T,
	db *gorm.DB,
	relation string,
) bool {
	t.Helper()
	var allowed bool
	if err := db.Raw(`
		SELECT COALESCE(bool_or(privilege.grantee = 0), false)
		  FROM pg_class AS relation
		  JOIN pg_namespace AS namespace ON namespace.oid = relation.relnamespace
		  LEFT JOIN LATERAL aclexplode(
		       COALESCE(relation.relacl, acldefault('r', relation.relowner))
		  ) AS privilege ON true
		 WHERE namespace.nspname = 'public' AND relation.relname = ?
	`, relation).Scan(&allowed).Error; err != nil {
		t.Fatal(err)
	}
	return allowed
}

func migration25PublicFunctionPrivilege(
	t *testing.T,
	db *gorm.DB,
	routine string,
) bool {
	t.Helper()
	var allowed bool
	if err := db.Raw(`
		SELECT COALESCE(bool_or(privilege.grantee = 0), false)
		  FROM pg_proc AS routine
		  LEFT JOIN LATERAL aclexplode(
		       COALESCE(routine.proacl, acldefault('f', routine.proowner))
		  ) AS privilege ON true
		 WHERE routine.oid = ?::regprocedure
	`, routine).Scan(&allowed).Error; err != nil {
		t.Fatal(err)
	}
	return allowed
}

func migration25DownBody(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("resolve migration 25 test path")
	}
	raw, err := os.ReadFile(filepath.Join(
		filepath.Dir(file), "..", "..", "migrations",
		"25_evm_sweep_reservations_and_lanes.down.sql",
	))
	if err != nil {
		t.Fatal(err)
	}
	body := strings.TrimSpace(string(raw))
	body = strings.TrimSpace(strings.TrimPrefix(body, "BEGIN;"))
	return strings.TrimSpace(strings.TrimSuffix(body, "COMMIT;"))
}

func requireMigration25Code(t *testing.T, err error, code, operation string) {
	t.Helper()
	if err == nil || postgresCode(err) != code {
		t.Fatalf("%s error = %T %v, want SQLSTATE %s", operation, err, err, code)
	}
}

func equalMigration25UUIDPointers(left, right *uuid.UUID) bool {
	return (left == nil && right == nil) ||
		(left != nil && right != nil && *left == *right)
}

func containsMigration25String(values []string, want string) bool {
	for _, value := range values {
		if value == want {
			return true
		}
	}
	return false
}
